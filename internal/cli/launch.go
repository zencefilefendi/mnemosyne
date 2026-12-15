package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// launch retains the child's terminal streams. For native Codex JSONL, every
// complete event is committed before it is forwarded to stdout.
func (a *App) launch(ctx context.Context, args []string) (int, error) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return 0, usage("run requires -- pi|omp|codex|claude [ARGS...]")
	}
	if a.json {
		return 0, usage("run forwards child stdout; use codex exec --json for structured events, not global --json")
	}
	name := filepath.Base(args[0])
	if name != "omp" && name != "codex" && name != "pi" && name != "claude" {
		return 0, usage("run supports pi, omp, codex and claude; use ingest for custom harnesses")
	}
	bin, err := exec.LookPath(args[0])
	if err != nil {
		return 0, fmt.Errorf("find %s executable: %w", name, err)
	}
	s, err := a.open(ctx, true)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	project, err := s.Project(ctx)
	if err != nil {
		return 0, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	session := model.Session{ID: model.NewID(), Harness: name, AdapterVersion: "1", WorkingDirectory: cwd, StartedAt: model.Now()}
	versionCtx, cancelVersion := context.WithTimeout(ctx, 3*time.Second)
	if reported, versionErr := exec.CommandContext(versionCtx, bin, "--version").Output(); versionErr == nil {
		session.HarnessVersion = strings.TrimSpace(string(reported))
	}
	cancelVersion()
	mnemoBin, err := executable()
	if err != nil {
		return 0, err
	}
	stream := name == "codex" && len(args) > 1 && args[1] == "exec" && contains(args[2:], "--json")
	childArgs := append([]string(nil), args[1:]...)
	if !stream {
		path, err := adapters.Attach(project.Root, name, mnemoBin)
		if err != nil {
			return 0, err
		}
		if name == "omp" || name == "pi" {
			childArgs = append([]string{"--extension", path}, childArgs...)
		}
		if name == "codex" {
			fmt.Fprintln(a.err, "mnemo: Codex hooks must be trusted in /hooks; configuration alone does not guarantee capture.")
		}
	}
	captureMode := "native hooks"
	if stream {
		captureMode = "codex exec JSONL"
	}
	recordedArgs := args
	if name == "pi" || name == "claude" {
		// Keep prompts and API keys in argv out of the launch event.
		recordedArgs = []string{name}
	}
	payload, err := json.Marshal(map[string]any{"command": recordedArgs, "working_directory": cwd, "capture": captureMode, "started_at": session.StartedAt, "recorder_version": a.version})
	if err != nil {
		return 0, err
	}
	// Native handlers leave a pending receipt outside SQLite until the recorder
	// acknowledges a commit. This survives recorder startup failures, hook
	// timeouts, and extension errors that the harness catches and suppresses.
	statusDir, err := os.MkdirTemp("", "mnemo-capture-")
	if err != nil {
		return 0, fmt.Errorf("prepare capture acknowledgements: %w", err)
	}
	defer os.RemoveAll(statusDir)
	cmd := exec.Command(bin, childArgs...)
	cmd.Stdin = a.in
	cmd.Stderr = a.err
	// Do not leak an outer session's ID into this independently launched capture.
	cmd.Env = withEnv(os.Environ(), map[string]string{
		"MNEMO_PROJECT": project.Root, "MNEMO_SESSION_ID": session.ID,
		"MNEMO_BIN": mnemoBin, "MNEMO_CAPTURE_STATUS_DIR": statusDir,
	})
	var stdout io.ReadCloser
	if stream {
		stdout, err = cmd.StdoutPipe()
		if err != nil {
			return 0, err
		}
		defer stdout.Close()
		// StdoutPipe's child-side descriptor also needs closing if preparation
		// succeeds but session persistence fails before the process starts.
		defer cmd.Stdout.(io.Closer).Close()
	} else {
		cmd.Stdout = a.out
	}
	if err := s.StartSession(ctx, session); err != nil {
		return 0, err
	}
	if _, err := s.Record(ctx, model.Input{SessionID: session.ID, Harness: name, AdapterVersion: "1", Type: "capture.started", WorkingDirectory: cwd, Payload: payload}); err != nil {
		a.recordLaunchFailure(s, session, "capture_started", err)
		return 0, err
	}
	fmt.Fprintf(a.err, "mnemo: session %s; database %s\n", terminalText(session.ID, false), terminalText(project.Database, false))
	if err := cmd.Start(); err != nil {
		a.recordLaunchFailure(s, session, "process_start", err)
		return 0, fmt.Errorf("start %s: %w", name, err)
	}
	// The child remains in the foreground process group. It receives terminal
	// signals directly; relay only targeted TERM, not terminal-generated INT,
	// which would otherwise be delivered twice and could force an agent exit.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	if stream {
		// os.Stdout otherwise terminates the recorder on a closed downstream
		// pipe. Receive SIGPIPE so writes return EPIPE and capture can drain.
		signal.Notify(signals, syscall.SIGPIPE)
	}
	stopped := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-signals:
				if sig == syscall.SIGTERM {
					_ = cmd.Process.Signal(sig)
				}
			case <-stopped:
				return
			}
		}
	}()
	var captureErr error
	if stream {
		captureErr = a.captureStream(ctx, s, session, stdout)
	}
	waitErr := cmd.Wait()
	signal.Stop(signals)
	close(stopped)
	code := 0
	if waitErr != nil {
		var exit *exec.ExitError
		if errors.As(waitErr, &exit) {
			code = exit.ExitCode()
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				code = 128 + int(status.Signal())
			}
		} else if captureErr == nil {
			captureErr = waitErr
		}
	}
	// Finalization is bounded independently of the child's termination.
	endCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Commit everything mnemo-hook spooled before observing the end, so no
	// event of this execution can be ordered after capture.ended.
	if drainErr := waitSpoolEmpty(endCtx, a, s, project.Root); drainErr != nil && captureErr == nil {
		captureErr = fmt.Errorf("commit spooled events: %w", drainErr)
	}
	if pending, statusErr := os.ReadDir(statusDir); captureErr == nil {
		if statusErr != nil {
			captureErr = fmt.Errorf("inspect native capture acknowledgements: %w", statusErr)
		} else if len(pending) != 0 {
			captureErr = errors.New("native recorder failed or did not acknowledge an event")
		}
	}
	observed, observationErr := s.Session(endCtx, session.ID)
	if captureErr == nil {
		if observationErr != nil {
			captureErr = observationErr
		} else if observed.EventCount <= 1 {
			captureErr = errors.New("no native harness events observed; check adapter loading and Codex hook trust")
		}
	}
	endPayload, _ := json.Marshal(map[string]any{"exit_code": code, "capture_error": captureErr != nil})
	_, recordErr := s.Record(endCtx, model.Input{SessionID: session.ID, Harness: name, AdapterVersion: "1", Type: "capture.ended", Payload: endPayload})
	endErr := s.EndSession(endCtx, session.ID, &code)
	if captureErr != nil {
		// Malformed child events are runtime capture failures, not invalid CLI
		// arguments. Preserve the diagnostic without inheriting input exit codes.
		return 0, fmt.Errorf("capture incomplete for session %s: %v", session.ID, captureErr)
	}
	if recordErr != nil {
		return 0, fmt.Errorf("record process end: %w", recordErr)
	}
	if endErr != nil {
		return 0, endErr
	}
	return code, nil
}

func (a *App) captureStream(ctx context.Context, s *store.Store, session model.Session, r io.Reader) error {
	reader := bufio.NewReader(r)
	source := ""
	var first error
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			input, err := adapters.Normalize("codex", session.ID, line)
			if err == nil {
				if input.SourceSessionID != "" {
					source = input.SourceSessionID
				} else {
					input.SourceSessionID = source
				}
				if input.WorkingDirectory == "" {
					input.WorkingDirectory = session.WorkingDirectory
				}
				_, err = s.Record(ctx, input)
			}
			if err != nil && first == nil {
				first = err
			}
			n, writeErr := a.out.Write(line)
			if writeErr == nil && n != len(line) {
				writeErr = io.ErrShortWrite
			}
			if writeErr != nil && first == nil {
				first = fmt.Errorf("forward child output: %w", writeErr)
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && first == nil {
				first = fmt.Errorf("read Codex stream: %w", readErr)
			}
			return first
		}
	}
}

func (a *App) recordLaunchFailure(s *store.Store, session model.Session, stage string, startErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, _ := json.Marshal(map[string]string{"stage": stage, "error": startErr.Error()})
	_, _ = s.Record(ctx, model.Input{SessionID: session.ID, Harness: session.Harness, AdapterVersion: "1", Type: "capture.failed", Payload: raw})
	_ = s.EndSession(ctx, session.ID, nil)
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
func withEnv(values []string, replacements map[string]string) []string {
	result := make([]string, 0, len(values)+len(replacements))
	for _, v := range values {
		key, _, _ := strings.Cut(v, "=")
		if _, ok := replacements[key]; !ok {
			result = append(result, v)
		}
	}
	for k, v := range replacements {
		result = append(result, k+"="+v)
	}
	return result
}
