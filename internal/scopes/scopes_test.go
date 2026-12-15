package scopes_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/scopes"
)

func fixture(t *testing.T) (string, scopes.Manifest) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".mnemo"), 0700); err != nil {
		t.Fatal(err)
	}
	catalog, err := cost.LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	return root, scopes.Manifest{Version: scopes.Version, Name: "analysis", ProjectID: "project", CreatedAt: "2026-11-17T00:00:00Z", SessionIDs: []string{"execution"}, ThroughSequence: 42, AccountingVersion: cost.AccountingVersion, PricingCatalog: catalog.Document, PricingHash: catalog.Hash, PricingAt: catalog.AsOf, Unit: "outcome", TreeSize: 42, TreeRoot: strings.Repeat("ab", 32)}
}

func TestScopeNamesNeverOverwriteAndAreProjectBound(t *testing.T) {
	root, m := fixture(t)
	hash, err := scopes.Save(root, m)
	if err != nil {
		t.Fatal(err)
	}
	changed := m
	changed.ThroughSequence = 99
	if _, err := scopes.Save(root, changed); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("scope overwritten: %v", err)
	}
	loaded, err := scopes.Load(root, m.Name, m.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Manifest.ThroughSequence != 42 || loaded.Hash != hash || loaded.Catalog.Hash != m.PricingHash {
		t.Fatalf("frozen selection/pricing changed: %+v", loaded.Manifest)
	}
	if _, err := scopes.Load(root, m.Name, "another-project"); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("scope crossed project: %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, ".mnemo", "scopes", m.Name+".json")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("scope permissions: %v %v", info, err)
	}
}

func TestScopeInvalidNamesAndVersionsDoNotPublish(t *testing.T) {
	for _, name := range []string{"", "../outside", "/absolute", ".hidden", "a/b", "a\\b", "name with spaces"} {
		t.Run(name, func(t *testing.T) {
			root, m := fixture(t)
			m.Name = name
			if _, err := scopes.Save(root, m); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("unsafe scope name accepted: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, ".mnemo", "scopes")); !os.IsNotExist(err) {
				t.Fatal("invalid input created state")
			}
		})
	}
	root, m := fixture(t)
	m.AccountingVersion = "obsolete"
	if _, err := scopes.Save(root, m); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("accounting drift accepted: %v", err)
	}
	m.AccountingVersion = cost.AccountingVersion
	m.PricingHash = "wrong"
	if _, err := scopes.Save(root, m); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("mismatched catalog accepted: %v", err)
	}
}

func TestConcurrentScopeCreatePublishesExactlyOneCompleteManifest(t *testing.T) {
	root, m := fixture(t)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			copy := m
			copy.ThroughSequence = int64(n + 1)
			_, err := scopes.Save(root, copy)
			results <- err
		}(n)
	}
	wg.Wait()
	close(results)
	success, conflicts := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, model.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	loaded, err := scopes.Load(root, m.Name, m.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if success != 1 || conflicts != 1 || (loaded.Manifest.ThroughSequence != 1 && loaded.Manifest.ThroughSequence != 2) {
		t.Fatal("scope publication was not exclusive/atomic")
	}
}

func TestScopeListIsReadOnlyAndPaginated(t *testing.T) {
	root, m := fixture(t)
	rows, err := scopes.List(root, m.ProjectID, "", 1)
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo", "scopes")); !os.IsNotExist(err) {
		t.Fatal("list created scope directory")
	}
	for _, name := range []string{"b", "a", "c"} {
		m.Name = name
		if _, err := scopes.Save(root, m); err != nil {
			t.Fatal(err)
		}
	}
	first, err := scopes.List(root, m.ProjectID, "", 2)
	if err != nil || len(first) != 2 || first[0].Name != "a" || first[1].Name != "b" {
		t.Fatal(first, err)
	}
	last, err := scopes.List(root, m.ProjectID, first[1].Name, 2)
	if err != nil || len(last) != 1 || last[0].Name != "c" {
		t.Fatal(last, err)
	}
}
