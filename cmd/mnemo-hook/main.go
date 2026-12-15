// Command mnemo-hook is the agent-side half of capture: it durably spools one
// hook payload and exits, then makes sure a drainer will commit it. It never
// touches SQLite, so the agent waits only for a process start and one fsync.
//
// Usage: mnemo-hook HARNESS PROJECT_ROOT MNEMO_EXECUTABLE
//
// It writes nothing to stdout (agents may read hook stdout as instructions)
// and exits 0 or 1 only: Claude Code treats 2 as "block this action".
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/spool"
)

const maxPayload = 256 << 20

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "mnemo-hook:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 4 {
		return fmt.Errorf("usage: mnemo-hook HARNESS PROJECT_ROOT MNEMO_EXECUTABLE")
	}
	harness, root, recorder := os.Args[1], os.Args[2], os.Args[3]
	if !filepath.IsAbs(root) || !filepath.IsAbs(recorder) {
		return fmt.Errorf("project root and recorder must be absolute paths")
	}
	now := time.Now()
	// A pending receipt outlives this process if it dies before spooling, so
	// `mnemo run` can report the capture as incomplete.
	var pending string
	if dir := os.Getenv("MNEMO_CAPTURE_STATUS_DIR"); dir != "" {
		f, err := os.CreateTemp(dir, harness+".")
		if err != nil {
			return fmt.Errorf("create pending receipt: %w", err)
		}
		f.Close()
		pending = f.Name()
	}
	payload, err := io.ReadAll(io.LimitReader(os.Stdin, maxPayload+1))
	if err != nil {
		return fmt.Errorf("read hook payload: %w", err)
	}
	if len(payload) > maxPayload {
		return fmt.Errorf("hook payload exceeds %d bytes", maxPayload)
	}
	if _, err := spool.Write(root, harness, os.Getenv("MNEMO_SESSION_ID"), payload, now); err != nil {
		return fmt.Errorf("spool observation: %w", err)
	}
	if pending != "" {
		if err := os.Remove(pending); err != nil {
			return fmt.Errorf("acknowledge receipt: %w", err)
		}
	}
	// The observation is durable now; starting the drainer is best effort.
	// The file is written before the lock is tested, and a drainer re-scans
	// after releasing it, so one of the two always sees this file.
	if lock, free, err := spool.TryLock(root); err == nil && free {
		lock.Unlock()
		startDrainer(root, recorder)
	}
	return nil
}

func startDrainer(root, recorder string) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer null.Close()
	cmd := exec.Command(recorder, "--project", root, "drain")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
	// Own session: the agent may kill the hook's process group at its deadline.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		// The drainer serves every session; a launch's identity rides in each file.
		if len(kv) >= 17 && kv[:17] == "MNEMO_SESSION_ID=" {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	if cmd.Start() == nil {
		cmd.Process.Release()
	}
}
