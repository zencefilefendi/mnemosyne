package checkpoint

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSignVerifyAndForgeries(t *testing.T) {
	t.Setenv("MNEMO_CONFIG_DIR", t.TempDir())
	key, err := LoadKey(true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadKey(true)
	if err != nil || !again.Equal(key) {
		t.Fatal("key not persisted")
	}
	path, _ := KeyPath()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("key permissions: %v %v", info, err)
	}
	c := Sign(key, "project", 42, "ab", time.Now())
	trusted := key.Public().(ed25519.PublicKey)
	if err := c.Check(trusted); err != nil {
		t.Fatal(err)
	}
	for name, forged := range map[string]func(Checkpoint) Checkpoint{
		"moved sequence": func(c Checkpoint) Checkpoint { c.Through = 41; return c },
		"other head":     func(c Checkpoint) Checkpoint { c.Head = "cd"; return c },
		"other project":  func(c Checkpoint) Checkpoint { c.ProjectID = "x"; return c },
	} {
		if forged(c).Check(trusted) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	_, stranger, _ := ed25519.GenerateKey(nil)
	foreign := Sign(stranger, "project", 42, "ab", time.Now())
	if foreign.Check(nil) != nil {
		t.Fatal("self-consistent foreign checkpoint rejected without a trust anchor")
	}
	if foreign.Check(trusted) == nil {
		t.Fatal("checkpoint signed by another key trusted")
	}
	root := t.TempDir()
	if _, err := Save(root, c); err != nil {
		t.Fatal(err)
	}
	loaded, paths, err := Load(root)
	if err != nil || len(loaded) != 1 || loaded[0] != c || filepath.Dir(paths[0]) != Dir(root) {
		t.Fatalf("round trip: %+v %v", loaded, err)
	}
}
