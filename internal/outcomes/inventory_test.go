package outcomes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func artifactOptions(t *testing.T, body string) Options {
	t.Helper()
	path := filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return Options{Path: path, IDField: "id", StatusField: "status", AcceptedStatus: "accepted"}
}

func loadArtifact(t *testing.T, opts Options) Inventory {
	t.Helper()
	inventory, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	return inventory
}

func TestDeduplicatedDenominatorAndExplicitStatuses(t *testing.T) {
	opts := artifactOptions(t, `[
		{"id":"z","status":"rejected"},
		{"id":"b","status":"accepted","session_id":"session-1","agent_id":"agent-1"},
		{"id":"a","status":"candidate"},
		{"id":"b","status":"accepted","session_id":"session-1","agent_id":"agent-1","title":"different ignored metadata"},
		{"id":"c","status":"confirmed"},
		{"id":"d","status":"Accepted"}
	]`)
	inventory := loadArtifact(t, opts)
	if inventory.Total != 5 || inventory.Accepted != 1 || inventory.DuplicateRows != 1 {
		t.Fatalf("wrong denominator or accepted count: %+v", inventory)
	}
	wantStatuses := []StatusCount{{"Accepted", 1}, {"accepted", 1}, {"candidate", 1}, {"confirmed", 1}, {"rejected", 1}}
	if !reflect.DeepEqual(inventory.Statuses, wantStatuses) {
		t.Fatalf("statuses = %#v; want %#v", inventory.Statuses, wantStatuses)
	}
	wantIDs := []string{"a", "b", "c", "d", "z"}
	for i, item := range inventory.Items {
		if item.ID != wantIDs[i] {
			t.Fatalf("items not sorted: %#v", inventory.Items)
		}
	}
	if inventory.Items[1].SessionID != "session-1" || inventory.Items[1].AgentID != "agent-1" {
		t.Fatalf("explicit lineage lost: %+v", inventory.Items[1])
	}
	for _, accepted := range []string{"confirmed", "Accepted", "candidate", "not-present"} {
		opts.AcceptedStatus = accepted
		got := loadArtifact(t, opts)
		want := 1
		if accepted == "not-present" {
			want = 0
		}
		if got.Accepted != want || got.Source.AcceptedStatus != accepted {
			t.Fatalf("exact status %q: got accepted %d", accepted, got.Accepted)
		}
	}
}

func TestNestedPointerEscapesArraysAndLiteralFields(t *testing.T) {
	opts := artifactOptions(t, `{"results":{"a/b":{"~items":[{"":{"finding.id":"literal","review/status":"confirmed","id":"wrong","status":"rejected"}}]}}}`)
	opts.Pointer = "/results/a~1b/~0items/0/"
	// The selected value must be an array, not an object.
	if _, err := Load(opts); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("selected object: %v", err)
	}
	opts = artifactOptions(t, `{"results":{"a/b":{"~items":[{"rows":[{"finding.id":"literal","review/status":"confirmed","id":"wrong","status":"rejected"}]}]}}}`)
	opts.Pointer = "/results/a~1b/~0items/0/rows"
	opts.IDField = "finding.id"
	opts.StatusField = "review/status"
	opts.AcceptedStatus = "confirmed"
	got := loadArtifact(t, opts)
	if got.Total != 1 || got.Accepted != 1 || got.Items[0].ID != "literal" {
		t.Fatalf("nested configured inventory: %+v", got)
	}
	if got.Source.Pointer != opts.Pointer || got.Source.IDField != opts.IDField || got.Source.StatusField != opts.StatusField {
		t.Fatalf("source options lost: %+v", got.Source)
	}
	emptyKey := artifactOptions(t, `{"":{"~1":[{"id":"empty-key","status":"accepted"}]}}`)
	emptyKey.Pointer = "//~01"
	if got := loadArtifact(t, emptyKey); got.Items[0].ID != "empty-key" {
		t.Fatalf("empty key or nonrecursive pointer escape failed: %+v", got)
	}
}

func TestNumericIDsRetainPrecisionAndCanonicalizeIntegers(t *testing.T) {
	opts := artifactOptions(t, `[
		{"id":9007199254740993,"status":"accepted"},
		{"id":9007199254740992,"status":"candidate"},
		{"id":1234567890123456789012345678901234567890,"status":"accepted"},
		{"id":-0,"status":"rejected"},
		{"id":"0","status":"rejected"},
		{"id":-123456789012345678901234567890,"status":"candidate"}
	]`)
	got := loadArtifact(t, opts)
	want := []string{"-123456789012345678901234567890", "0", "1234567890123456789012345678901234567890", "9007199254740992", "9007199254740993"}
	if got.Total != len(want) || got.Accepted != 2 || got.DuplicateRows != 1 {
		t.Fatalf("numeric IDs collapsed or changed: %+v", got)
	}
	for i, id := range want {
		if got.Items[i].ID != id {
			t.Fatalf("numeric ID = %q; want %q", got.Items[i].ID, id)
		}
	}
}

func TestConflictingStatusOrLineage(t *testing.T) {
	for name, body := range map[string]string{
		"status":       `[{"id":"same","status":"accepted"},{"id":"same","status":"rejected"}]`,
		"session":      `[{"id":"same","status":"accepted","session_id":"one"},{"id":"same","status":"accepted","session_id":"two"}]`,
		"agent":        `[{"id":"same","status":"accepted","session_id":"one","agent_id":"a"},{"id":"same","status":"accepted","session_id":"one","agent_id":"b"}]`,
		"missing link": `[{"id":"same","status":"accepted"},{"id":"same","status":"accepted","session_id":"one"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(artifactOptions(t, body))
			if !errors.Is(err, model.ErrConflict) {
				t.Fatalf("error = %v; want conflict", err)
			}
			if !reflect.DeepEqual(got, Inventory{}) {
				t.Fatalf("partial inventory returned: %+v", got)
			}
		})
	}
}

func TestEmptyArrayIsARealZeroInventory(t *testing.T) {
	opts := artifactOptions(t, `[]`)
	got := loadArtifact(t, opts)
	if got.Total != 0 || got.Accepted != 0 || got.DuplicateRows != 0 || got.Source.Hash == "" || got.Source.Path == "" {
		t.Fatalf("empty inventory: %+v", got)
	}
	if got.Items == nil || got.Statuses == nil {
		t.Fatal("empty inventory should encode empty arrays rather than null")
	}
}

func TestInvalidArtifacts(t *testing.T) {
	for name, body := range map[string]string{
		"empty": "", "malformed": `[{"id":"secret`, "trailing JSON": `[] {}`,
		"trailing garbage": `[] secret`, "invalid UTF8": "[\xff]",
		"duplicate key":         `[{"id":"a","id":"b","status":"accepted"}]`,
		"escaped duplicate key": `[{"id":"a","\u0069d":"b","status":"accepted"}]`,
		"ignored duplicate key": `[{"id":"a","status":"accepted","ignored":{"secret":1,"secret":2}}]`,
		"duplicate root key":    `{"rows":[],"rows":[]}`,
		"not array":             `{}`, "null": `null`, "nonobject row": `["accepted"]`,
		"missing ID": `[{"status":"accepted"}]`, "empty ID": `[{"id":"","status":"accepted"}]`,
		"null ID": `[{"id":null,"status":"accepted"}]`, "boolean ID": `[{"id":true,"status":"accepted"}]`,
		"object ID": `[{"id":{},"status":"accepted"}]`, "fraction ID": `[{"id":1.5,"status":"accepted"}]`,
		"decimal ID": `[{"id":1.0,"status":"accepted"}]`, "exponent ID": `[{"id":1e3,"status":"accepted"}]`,
		"missing status": `[{"id":"a"}]`, "empty status": `[{"id":"a","status":""}]`,
		"number status": `[{"id":"a","status":1}]`, "null status": `[{"id":"a","status":null}]`,
		"agent without session": `[{"id":"a","status":"accepted","agent_id":"agent"}]`,
		"null session":          `[{"id":"a","status":"accepted","session_id":null}]`,
		"numeric agent":         `[{"id":"a","status":"accepted","session_id":"s","agent_id":1}]`,
		"empty session":         `[{"id":"a","status":"accepted","session_id":""}]`,
		"empty agent":           `[{"id":"a","status":"accepted","session_id":"s","agent_id":""}]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(artifactOptions(t, body))
			if !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("error = %v; want invalid", err)
			}
			if !reflect.DeepEqual(got, Inventory{}) {
				t.Fatalf("partial inventory returned: %+v", got)
			}
		})
	}
}

func TestInvalidPointersAndOptions(t *testing.T) {
	opts := artifactOptions(t, `{"results":{"items":[[{"id":"a","status":"accepted"}]]}}`)
	for _, pointer := range []string{"results", "#/results", "/missing", "/results/items/-", "/results/items/01", "/results/items/+0", "/results/items/-1", "/results/items/1", "/results/items/9999999999999999999999999", "/results/items/", "/results/~2", "/results/~", "/results/items/0/0/id/child", "/results/items/0/0/id"} {
		t.Run(pointer, func(t *testing.T) {
			copy := opts
			copy.Pointer = pointer
			if _, err := Load(copy); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("error = %v; want invalid", err)
			}
		})
	}
	for _, field := range []string{"path", "id", "status", "accepted"} {
		copy := opts
		switch field {
		case "path":
			copy.Path = ""
		case "id":
			copy.IDField = ""
		case "status":
			copy.StatusField = ""
		case "accepted":
			copy.AcceptedStatus = ""
		}
		if _, err := Load(copy); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("empty %s option: %v", field, err)
		}
	}
}

func TestMissingArtifact(t *testing.T) {
	opts := Options{Path: filepath.Join(t.TempDir(), "missing.json"), IDField: "id", StatusField: "status", AcceptedStatus: "accepted"}
	if _, err := Load(opts); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("error = %v; want not found", err)
	}
}

func TestSourceHashTracksExactBytesWithoutMutation(t *testing.T) {
	body := `[{"id":"a","status":"accepted"}]`
	opts := artifactOptions(t, body)
	first := loadArtifact(t, opts)
	second := loadArtifact(t, opts)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("same artifact did not reproduce the same inventory")
	}
	hash := sha256.Sum256([]byte(body))
	if want := "sha256:" + hex.EncodeToString(hash[:]); first.Source.Hash != want {
		t.Fatalf("hash = %q; want %q", first.Source.Hash, want)
	}
	if !filepath.IsAbs(first.Source.Path) {
		t.Fatalf("source path must be absolute: %q", first.Source.Path)
	}
	unchanged, err := os.ReadFile(opts.Path)
	if err != nil || string(unchanged) != body {
		t.Fatalf("artifact changed during loading: %v", err)
	}
	if err := os.WriteFile(opts.Path, []byte(body+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	third := loadArtifact(t, opts)
	if first.Source.Hash == third.Source.Hash || !reflect.DeepEqual(first.Items, third.Items) {
		t.Fatal("byte-only change must change hash without changing inventory items")
	}
}

func TestSensitiveFieldsAreNeverEmittedOrInferred(t *testing.T) {
	const secret = "SENSITIVE-CONTENT-DO-NOT-EMIT"
	opts := artifactOptions(t, `[{"id":"safe","status":"candidate","title":"`+secret+`","body":"confirmed accepted session_id=guessed agent_id=guessed","unknown":{"secret":"`+secret+`"}}]`)
	got := loadArtifact(t, opts)
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "guessed") || strings.Contains(string(encoded), "title") || strings.Contains(string(encoded), "unknown") {
		t.Fatalf("sensitive or unknown field escaped inventory projection: %s", encoded)
	}
	if got.Accepted != 0 || got.Items[0].SessionID != "" || got.Items[0].AgentID != "" {
		t.Fatalf("prose was used as semantic evidence: %+v", got)
	}
	for _, body := range []string{
		`[{"id":"` + secret + `","status":42}]`,
		`[{"id":"` + secret + `","status":"accepted"},{"id":"` + secret + `","status":"candidate"}]`,
		`[{"id":"safe","status":"accepted","` + secret + `":1,"` + secret + `":2}]`,
		`[{"id":"safe","status":"` + secret,
	} {
		_, err := Load(artifactOptions(t, body))
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("error must be present and redact artifact content: %v", err)
		}
	}
}
