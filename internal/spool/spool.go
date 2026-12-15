// Package spool is the durable hand-off between hooks and the recorder.
//
// A hook writes one file per observation and exits: no SQLite, no lock wait,
// no schema check on the agent's critical path. The file is fsynced and
// atomically renamed into place, so once a hook reports success the
// observation survives a recorder crash, a locked or migrating database, and
// power loss. A single drainer commits files in name order; names begin with
// the receipt time in nanoseconds, so name order is receipt order.
//
// This package deliberately imports nothing that links SQLite: process start
// time is most of a hook's cost.
package spool

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Version is the envelope format.
const Version = 1

// Envelope is the first line of a spool file; the original payload follows
// byte-for-byte after the newline.
type Envelope struct {
	Version    int    `json:"v"`
	Harness    string `json:"harness"`
	Session    string `json:"session,omitempty"`
	ReceivedAt string `json:"received_at"`
}

// Dir is the spool directory of an initialized project.
func Dir(root string) string { return filepath.Join(root, ".mnemo", "spool") }

// FailedDir holds files the recorder could not interpret, with a reason.
func FailedDir(root string) string { return filepath.Join(Dir(root), "failed") }

func ensureDir(root string) (string, error) {
	base := filepath.Join(root, ".mnemo")
	info, err := os.Lstat(base)
	if err != nil {
		return "", fmt.Errorf("project is not initialized: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New(".mnemo is not a local directory")
	}
	dir := Dir(root)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err = os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("spool is not a local directory")
	}
	return dir, nil
}

func validHarness(harness string) bool {
	if harness == "" || len(harness) > 32 {
		return false
	}
	for _, r := range harness {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Write durably stores one observation and returns its file name.
func Write(root, harness, session string, payload []byte, now time.Time) (string, error) {
	if !validHarness(harness) {
		return "", fmt.Errorf("invalid harness %q", harness)
	}
	if len(session) > 128 || strings.ContainsAny(session, "\n\r") {
		return "", errors.New("invalid capture session")
	}
	dir, err := ensureDir(root)
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(Envelope{Version: Version, Harness: harness, Session: session, ReceivedAt: now.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%019d-%s.%s.json", now.UnixNano(), randomHex(8), harness)
	tmp := filepath.Join(dir, ".tmp-"+randomHex(8))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	w := bufio.NewWriterSize(f, 64<<10)
	w.Write(header)
	w.WriteByte('\n')
	w.Write(payload)
	if err := w.Flush(); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return "", err
	}
	ok = true
	// The rename itself must survive power loss too.
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return name, nil
}

// List returns pending file names in receipt order. Temporary files and the
// failed directory are never listed.
func List(root string) ([]string, error) {
	entries, err := os.ReadDir(Dir(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.Type().IsRegular() && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// Read parses one spool file.
func Read(root, name string) (Envelope, []byte, error) {
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return Envelope{}, nil, fmt.Errorf("invalid spool name %q", name)
	}
	data, err := os.ReadFile(filepath.Join(Dir(root), name))
	if err != nil {
		return Envelope{}, nil, err
	}
	line, payload, found := bytes.Cut(data, []byte("\n"))
	if !found {
		return Envelope{}, nil, errors.New("spool file has no envelope")
	}
	var env Envelope
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&env); err != nil {
		return Envelope{}, nil, fmt.Errorf("spool envelope: %w", err)
	}
	if env.Version != Version || !validHarness(env.Harness) {
		return Envelope{}, nil, fmt.Errorf("unsupported spool envelope %+v", env)
	}
	if _, err := time.Parse(time.RFC3339Nano, env.ReceivedAt); err != nil {
		return Envelope{}, nil, fmt.Errorf("spool receipt time: %w", err)
	}
	return env, payload, nil
}

// Remove deletes a committed file.
func Remove(root, name string) error {
	err := os.Remove(filepath.Join(Dir(root), name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Quarantine moves a file the recorder cannot interpret out of the queue,
// keeping it and the reason as evidence instead of blocking later files.
func Quarantine(root, name string, reason error) error {
	failed := FailedDir(root)
	if err := os.MkdirAll(failed, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(failed, name+".error"), []byte(reason.Error()+"\n"), 0600); err != nil {
		return err
	}
	return os.Rename(filepath.Join(Dir(root), name), filepath.Join(failed, name))
}

// Lock is the single-drainer lock. The kernel releases it when the holder
// exits, however it exits, so a crashed drainer never wedges the queue.
type Lock struct{ f *os.File }

// TryLock acquires the drainer lock without waiting; ok is false if held.
func TryLock(root string) (lock *Lock, ok bool, err error) { return lockSpool(root, false) }

// WaitLock acquires the drainer lock, waiting for a running drainer.
func WaitLock(root string) (*Lock, error) {
	lock, _, err := lockSpool(root, true)
	return lock, err
}

func lockSpool(root string, wait bool) (*Lock, bool, error) {
	dir, err := ensureDir(root)
	if err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".drainer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		f.Close()
		return nil, false, nil
	}
	if err != nil {
		f.Close()
		return nil, false, err
	}
	return &Lock{f: f}, true, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	err := l.f.Close()
	l.f = nil
	return err
}
