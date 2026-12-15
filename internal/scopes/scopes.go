// Package scopes stores explicit, immutable analysis boundaries outside the
// research agent's context. A manifest contains metadata, never prompt bodies.
package scopes

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/outcomes"
)

// Version 2 adds the Merkle tree head at the scope's boundary, so a report
// can show its evidence was not rewritten after the scope was frozen.
const Version = 2

type Manifest struct {
	Version           int                 `json:"version"`
	Name              string              `json:"name"`
	ProjectID         string              `json:"project_id"`
	CreatedAt         string              `json:"created_at"`
	SessionIDs        []string            `json:"session_ids"`
	ThroughSequence   int64               `json:"through_sequence"`
	AccountingVersion string              `json:"accounting_version"`
	PricingCatalog    string              `json:"pricing_catalog"`
	PricingHash       string              `json:"pricing_hash"`
	PricingAt         string              `json:"pricing_at"`
	Unit              string              `json:"unit"`
	Outcomes          *outcomes.Inventory `json:"outcomes"`
	TreeSize          uint64              `json:"tree_size"`
	TreeRoot          string              `json:"tree_root"`
}

type Loaded struct {
	Manifest Manifest
	Hash     string
	Catalog  cost.Catalog
}

type View struct {
	Name            string `json:"name"`
	CreatedAt       string `json:"created_at"`
	Executions      int    `json:"executions"`
	ThroughSequence int64  `json:"through_sequence"`
	Accepted        *int   `json:"accepted_outcomes"`
	Hash            string `json:"hash"`
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for i, c := range []byte(name) {
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !alnum && (i == 0 || (c != '-' && c != '_' && c != '.')) {
			return false
		}
	}
	return true
}

func directory(root string, create bool) (string, error) {
	state := filepath.Join(root, ".mnemo")
	info, err := os.Lstat(state)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("scope project state: %w", model.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("scope state must be a local directory: %w", model.ErrInvalid)
	}
	path := filepath.Join(state, "scopes")
	if create {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("scope directory: %w", model.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("scopes must be a local directory: %w", model.ErrInvalid)
	}
	return path, nil
}

func Validate(m Manifest, projectID string) (cost.Catalog, error) {
	invalid := func(message string) (cost.Catalog, error) {
		return cost.Catalog{}, fmt.Errorf("scope %s: %w", message, model.ErrInvalid)
	}
	if m.Version != Version || len(m.TreeRoot) != 64 || !validName(m.Name) || m.ProjectID == "" || m.ThroughSequence < 0 || m.SessionIDs == nil || strings.TrimSpace(m.Unit) == "" {
		return invalid("has invalid identity, version, boundary, or unit")
	}
	if m.ProjectID != projectID {
		return cost.Catalog{}, fmt.Errorf("scope belongs to another project: %w", model.ErrConflict)
	}
	if m.AccountingVersion != cost.AccountingVersion {
		return cost.Catalog{}, fmt.Errorf("scope accounting version differs from this executable: %w", model.ErrConflict)
	}
	if _, err := time.Parse(time.RFC3339Nano, m.CreatedAt); err != nil {
		return invalid("created_at is invalid")
	}
	catalog, err := cost.ParseCatalog([]byte(m.PricingCatalog))
	if err != nil {
		return cost.Catalog{}, fmt.Errorf("scope pricing catalog: %w", err)
	}
	if catalog.Hash != m.PricingHash {
		return invalid("pricing hash does not match stored catalog")
	}
	if m.PricingAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, m.PricingAt); err != nil {
			return invalid("pricing_at is invalid")
		}
	}
	seen := make(map[string]bool, len(m.SessionIDs))
	for _, id := range m.SessionIDs {
		if strings.TrimSpace(id) == "" || seen[id] {
			return invalid("execution IDs must be nonempty and distinct")
		}
		seen[id] = true
	}
	if m.Outcomes != nil {
		i := m.Outcomes
		if i.Source.AcceptedStatus == "" || i.Total != len(i.Items) || i.DuplicateRows < 0 || i.Source.Hash == "" {
			return invalid("outcome snapshot is inconsistent")
		}
		ids := make(map[string]bool, len(i.Items))
		accepted := 0
		statuses := make(map[string]int)
		for _, item := range i.Items {
			if item.ID == "" || item.Status == "" || ids[item.ID] || (item.AgentID != "" && item.SessionID == "") {
				return invalid("outcome snapshot identities are invalid")
			}
			ids[item.ID] = true
			statuses[item.Status]++
			if item.Status == i.Source.AcceptedStatus {
				accepted++
			}
			if item.SessionID != "" && !seen[item.SessionID] {
				return cost.Catalog{}, fmt.Errorf("scope outcome links outside its execution selection: %w", model.ErrConflict)
			}
		}
		if accepted != i.Accepted || len(statuses) != len(i.Statuses) {
			return invalid("outcome counts are inconsistent")
		}
		for _, s := range i.Statuses {
			if statuses[s.Status] != s.Count {
				return invalid("outcome status counts are inconsistent")
			}
			delete(statuses, s.Status)
		}
		if len(statuses) != 0 {
			return invalid("outcome statuses are inconsistent")
		}
	}
	return catalog, nil
}

// Save never replaces a name. New analysis boundaries require new names; raw
// evidence and existing manifests are never rewritten.
func Save(root string, m Manifest) (string, error) {
	if _, err := Validate(m, m.ProjectID); err != nil {
		return "", err
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	body = append(body, '\n')
	dir, err := directory(root, true)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, m.Name+".json")
	file, err := os.CreateTemp(dir, ".scope-pending-")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(body); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := os.Link(file.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("scope name already exists: %w", model.ErrConflict)
		}
		return "", err
	}
	return digest(body), nil
}

func Load(root, name, projectID string) (Loaded, error) {
	if !validName(name) {
		return Loaded{}, fmt.Errorf("invalid scope name: %w", model.ErrInvalid)
	}
	dir, err := directory(root, false)
	if err != nil {
		return Loaded{}, err
	}
	path := filepath.Join(dir, name+".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Loaded{}, fmt.Errorf("scope not found: %w", model.ErrNotFound)
	}
	if err != nil {
		return Loaded{}, err
	}
	if !info.Mode().IsRegular() {
		return Loaded{}, fmt.Errorf("scope must be a regular local file: %w", model.ErrInvalid)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return Loaded{}, err
	}
	var m Manifest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return Loaded{}, fmt.Errorf("invalid scope JSON: %w", model.ErrInvalid)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Loaded{}, fmt.Errorf("invalid trailing scope data: %w", model.ErrInvalid)
	}
	if m.Name != name {
		return Loaded{}, fmt.Errorf("scope name differs from its manifest: %w", model.ErrConflict)
	}
	catalog, err := Validate(m, projectID)
	if err != nil {
		return Loaded{}, err
	}
	return Loaded{Manifest: m, Hash: digest(body), Catalog: catalog}, nil
}

func Describe(m Manifest, hash string) View {
	v := View{Name: m.Name, CreatedAt: m.CreatedAt, Executions: len(m.SessionIDs), ThroughSequence: m.ThroughSequence, Hash: hash}
	if m.Outcomes != nil {
		accepted := m.Outcomes.Accepted
		v.Accepted = &accepted
	}
	return v
}

func List(root, projectID, after string, limit int) ([]View, error) {
	if limit < 1 || limit > 10000 {
		return nil, fmt.Errorf("scope list limit must be 1..10000: %w", model.ErrInvalid)
	}
	dir, err := directory(root, false)
	if errors.Is(err, model.ErrNotFound) {
		return []View{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			name := strings.TrimSuffix(entry.Name(), ".json")
			if name > after {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	if len(names) > limit {
		names = names[:limit]
	}
	rows := make([]View, 0, len(names))
	for _, name := range names {
		loaded, err := Load(root, name, projectID)
		if err != nil {
			return nil, err
		}
		rows = append(rows, Describe(loaded.Manifest, loaded.Hash))
	}
	return rows, nil
}

func digest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}
