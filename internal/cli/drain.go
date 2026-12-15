package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/spool"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

// drainIdle is how long a background drainer waits for new files before it
// exits; hooks start a new one when needed.
func drainIdle() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("MNEMO_DRAIN_IDLE_MS")); err == nil && v >= 0 {
		return time.Duration(v) * time.Millisecond
	}
	return 30 * time.Second
}

const drainPoll = 25 * time.Millisecond

func (a *App) drain(ctx context.Context, args []string) error {
	f := a.flags("drain")
	wait := f.Bool("wait", false, "wait for a running drainer, then drain until empty and exit")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("drain takes no positional arguments")
	}
	root, err := a.root(true)
	if err != nil {
		return err
	}
	var lock *spool.Lock
	if *wait {
		if lock, err = spool.WaitLock(root); err != nil {
			return err
		}
	} else {
		var free bool
		if lock, free, err = spool.TryLock(root); err != nil || !free {
			return err // Another drainer owns the queue.
		}
	}
	s, err := a.open(ctx, true)
	if err != nil {
		lock.Unlock()
		return err
	}
	defer s.Close()
	committed, quarantined, err := drainSpool(ctx, a, s, root, lock, !*wait)
	if err != nil {
		return fmt.Errorf("drain stopped after %d committed, %d quarantined: %w", committed, quarantined, err)
	}
	return a.print(map[string]int{"committed": committed, "quarantined": quarantined},
		fmt.Sprintf("Committed %d spooled observations; quarantined %d\n", committed, quarantined))
}

// drainSpool commits spool files in receipt order while holding lock. With
// linger it polls until idle; then it releases the lock and re-scans, so a
// file written just before release is never stranded. It returns with the
// lock released.
func drainSpool(ctx context.Context, a *App, s *store.Store, root string, lock *spool.Lock, linger bool) (committed, quarantined int, err error) {
	idleSince := time.Now()
	backoff := drainPoll
	for {
		names, err := spool.List(root)
		if err != nil {
			lock.Unlock()
			return committed, quarantined, err
		}
		if len(names) == 0 {
			if linger && time.Since(idleSince) < drainIdle() {
				select {
				case <-ctx.Done():
					lock.Unlock()
					return committed, quarantined, ctx.Err()
				case <-time.After(drainPoll):
				}
				continue
			}
			lock.Unlock()
			// A hook writes before it tests the lock; re-scan after release.
			if names, err = spool.List(root); err != nil || len(names) == 0 {
				return committed, quarantined, err
			}
			var free bool
			if lock, free, err = spool.TryLock(root); err != nil || !free {
				return committed, quarantined, err // Someone else took over.
			}
			continue
		}
		for _, name := range names {
			outcome, err := commitSpoolFile(ctx, a, s, root, name)
			switch outcome {
			case spoolCommitted:
				committed++
				backoff = drainPoll
			case spoolQuarantined:
				quarantined++
				fmt.Fprintln(a.err, "mnemo: quarantined", name+":", terminalText(err.Error(), false))
			case spoolRetry:
				// Keep receipt order: stop this pass and retry the same file.
				fmt.Fprintln(a.err, "mnemo: will retry", name+":", terminalText(err.Error(), false))
				select {
				case <-ctx.Done():
					lock.Unlock()
					return committed, quarantined, ctx.Err()
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, 2*time.Second)
			}
			if outcome == spoolRetry {
				break
			}
		}
		idleSince = time.Now()
	}
}

type spoolOutcome int

const (
	spoolCommitted spoolOutcome = iota
	spoolQuarantined
	spoolRetry
)

// commitSpoolFile delivers one file exactly once: its receipt is written in
// the event's transaction, and a file whose receipt exists is only removed.
func commitSpoolFile(ctx context.Context, a *App, s *store.Store, root, name string) (spoolOutcome, error) {
	done, err := s.SpoolCommitted(ctx, name)
	if err != nil {
		return spoolRetry, err
	}
	if done {
		return spoolCommitted, spool.Remove(root, name)
	}
	env, payload, err := spool.Read(root, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return spoolCommitted, nil // Removed by a previous holder.
		}
		return spoolQuarantined, quarantine(root, name, err)
	}
	switch env.Harness {
	case "claude", "codex", "gemini":
		err = a.recordHook(ctx, s, env.Harness, payload, env.Session, env.ReceivedAt, name)
	case "pi", "omp", "opencode":
		err = recordExtension(ctx, s, env, payload, name)
	default:
		// No retry can make an unknown harness supported: quarantine it
		// instead of blocking every later file behind it.
		err = usage("unsupported spooled harness %q", env.Harness)
	}
	var invalid usageError
	// Invalid input and identity conflicts cannot succeed on retry.
	if errors.As(err, &invalid) || errors.Is(err, model.ErrInvalid) || errors.Is(err, model.ErrConflict) {
		return spoolQuarantined, quarantine(root, name, err)
	}
	if err != nil {
		return spoolRetry, err
	}
	return spoolCommitted, spool.Remove(root, name)
}

// recordExtension commits an observation an extension harness spooled: the
// envelope carries what mnemo ingest took as flags.
func recordExtension(ctx context.Context, s *store.Store, env spool.Envelope, payload []byte, name string) error {
	if env.Session == "" {
		return usage("%s spool file has no capture session", env.Harness)
	}
	input, err := adapters.Normalize(env.Harness, env.Session, payload)
	if err != nil {
		return err
	}
	if env.SourceSession != "" {
		input.SourceSessionID = env.SourceSession
	}
	if env.Cwd != "" {
		input.WorkingDirectory = env.Cwd
	}
	if env.Agent != "" {
		input.AgentID = env.Agent
	}
	if env.ParentAgent != "" {
		input.ParentAgentID = env.ParentAgent
	}
	input.ReceivedAt, input.SpoolName = env.ReceivedAt, name
	_, err = s.Record(ctx, input)
	return err
}

func quarantine(root, name string, reason error) error {
	if err := spool.Quarantine(root, name, reason); err != nil {
		return fmt.Errorf("%v (and quarantine failed: %w)", reason, err)
	}
	return reason
}

// waitSpoolEmpty returns once every spooled file is committed. A file is
// removed only after its transaction commits, so an empty spool means all
// observations are stored. An idle background drainer may hold the lock for
// its linger period: then this waits for it to drain instead of the lock.
func waitSpoolEmpty(ctx context.Context, a *App, s *store.Store, root string) error {
	for {
		names, err := spool.List(root)
		if err != nil || len(names) == 0 {
			return err
		}
		lock, free, err := spool.TryLock(root)
		if err != nil {
			return err
		}
		if free {
			if _, _, err := drainSpool(ctx, a, s, root, lock, false); err != nil {
				return err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d spooled observations not committed: %w", len(names), ctx.Err())
		case <-time.After(drainPoll):
		}
	}
}
