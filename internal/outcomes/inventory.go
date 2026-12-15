// Package outcomes inventories explicit statuses in independent JSON exports.
package outcomes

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
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

type Options struct {
	Path           string
	Pointer        string
	IDField        string
	StatusField    string
	AcceptedStatus string
}

type Source struct {
	Path           string `json:"path"`
	Hash           string `json:"hash"`
	Pointer        string `json:"pointer"`
	IDField        string `json:"id_field"`
	StatusField    string `json:"status_field"`
	AcceptedStatus string `json:"accepted_status"`
}

type StatusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

type Item struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	SessionID string `json:"session_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
}

type Inventory struct {
	Source        Source        `json:"source"`
	Total         int           `json:"total"`
	Accepted      int           `json:"accepted"`
	DuplicateRows int           `json:"duplicate_rows"`
	Statuses      []StatusCount `json:"statuses"`
	Items         []Item        `json:"items"`
}

// Load reads an artifact without modifying it. Callers supply the field and
// accepted-status defaults; statuses are compared exactly, without inference.
func Load(opts Options) (Inventory, error) {
	if opts.Path == "" || opts.IDField == "" || opts.StatusField == "" || opts.AcceptedStatus == "" {
		return Inventory{}, invalid("artifact options are incomplete")
	}
	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return Inventory{}, invalid("artifact path is invalid")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inventory{}, fmt.Errorf("outcome artifact does not exist: %w", model.ErrNotFound)
		}
		return Inventory{}, fmt.Errorf("read outcome artifact: %w", err)
	}
	if !utf8.Valid(body) {
		return Inventory{}, invalid("artifact is not valid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	root, err := readValue(decoder)
	if err != nil {
		return Inventory{}, invalid("artifact is not valid JSON or has duplicate object keys")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Inventory{}, invalid("artifact contains trailing data")
	}
	selected, err := selectPointer(root, opts.Pointer)
	if err != nil {
		return Inventory{}, err
	}
	rows, ok := selected.([]any)
	if !ok {
		return Inventory{}, invalid("artifact selector must identify an array")
	}
	hash := sha256.Sum256(body)
	inventory := Inventory{
		Source: Source{
			Path: path, Hash: "sha256:" + hex.EncodeToString(hash[:]),
			Pointer: opts.Pointer, IDField: opts.IDField,
			StatusField: opts.StatusField, AcceptedStatus: opts.AcceptedStatus,
		},
		Items: make([]Item, 0, len(rows)), Statuses: make([]StatusCount, 0),
	}
	seen := make(map[string]Item, len(rows))
	counts := make(map[string]int)
	for _, row := range rows {
		object, ok := row.(map[string]any)
		if !ok {
			return Inventory{}, invalid("every outcome row must be an object")
		}
		id, ok := itemID(object[opts.IDField])
		if !ok {
			return Inventory{}, invalid("outcome row has a missing or invalid ID")
		}
		status, ok := object[opts.StatusField].(string)
		if !ok || status == "" {
			return Inventory{}, invalid("outcome row has a missing or invalid status")
		}
		sessionID, err := lineage(object, "session_id")
		if err != nil {
			return Inventory{}, err
		}
		agentID, err := lineage(object, "agent_id")
		if err != nil {
			return Inventory{}, err
		}
		if agentID != "" && sessionID == "" {
			return Inventory{}, invalid("outcome agent lineage requires session lineage")
		}
		item := Item{ID: id, Status: status, SessionID: sessionID, AgentID: agentID}
		if previous, exists := seen[id]; exists {
			if previous != item {
				return Inventory{}, fmt.Errorf("outcome ID has conflicting status or lineage: %w", model.ErrConflict)
			}
			inventory.DuplicateRows++
			continue
		}
		seen[id] = item
		inventory.Items = append(inventory.Items, item)
		counts[status]++
		if status == opts.AcceptedStatus {
			inventory.Accepted++
		}
	}
	inventory.Total = len(inventory.Items)
	sort.Slice(inventory.Items, func(i, j int) bool { return inventory.Items[i].ID < inventory.Items[j].ID })
	for status, count := range counts {
		inventory.Statuses = append(inventory.Statuses, StatusCount{Status: status, Count: count})
	}
	sort.Slice(inventory.Statuses, func(i, j int) bool { return inventory.Statuses[i].Status < inventory.Statuses[j].Status })
	return inventory, nil
}

func invalid(message string) error {
	return fmt.Errorf("%s: %w", message, model.ErrInvalid)
}

func lineage(object map[string]any, field string) (string, error) {
	value, exists := object[field]
	if !exists {
		return "", nil
	}
	text, ok := value.(string)
	if !ok || text == "" {
		return "", invalid("outcome row has invalid lineage")
	}
	return text, nil
}

func itemID(value any) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, value != ""
	case json.Number:
		// JSON integer tokens already have canonical decimal spelling except
		// negative zero. Never convert through floating point or fixed-width
		// integers, so arbitrarily large exported IDs stay exact.
		text := value.String()
		if strings.ContainsAny(text, ".eE") {
			return "", false
		}
		if text == "-0" {
			return "0", true
		}
		return text, true
	default:
		return "", false
	}
}

// readValue checks duplicate keys at every depth, including ignored fields.
// Decoder errors are deliberately never returned: they may quote artifact data.
func readValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok {
				return nil, model.ErrInvalid
			}
			if _, exists := object[name]; exists {
				return nil, model.ErrInvalid
			}
			value, err := readValue(decoder)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return object, nil
	case '[':
		array := make([]any, 0)
		for decoder.More() {
			value, err := readValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return array, nil
	default:
		return nil, model.ErrInvalid
	}
}

func selectPointer(root any, pointer string) (any, error) {
	if pointer == "" {
		return root, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, invalid("artifact selector is not a JSON pointer")
	}
	current := root
	for _, encoded := range strings.Split(pointer[1:], "/") {
		var decoded strings.Builder
		for i := 0; i < len(encoded); i++ {
			if encoded[i] != '~' {
				decoded.WriteByte(encoded[i])
				continue
			}
			i++
			if i == len(encoded) || (encoded[i] != '0' && encoded[i] != '1') {
				return nil, invalid("artifact selector has an invalid escape")
			}
			if encoded[i] == '0' {
				decoded.WriteByte('~')
			} else {
				decoded.WriteByte('/')
			}
		}
		segment := decoded.String()
		switch value := current.(type) {
		case map[string]any:
			var exists bool
			current, exists = value[segment]
			if !exists {
				return nil, invalid("artifact selector does not exist")
			}
		case []any:
			if segment == "" || (len(segment) > 1 && segment[0] == '0') {
				return nil, invalid("artifact selector has an invalid array index")
			}
			for _, digit := range segment {
				if digit < '0' || digit > '9' {
					return nil, invalid("artifact selector has an invalid array index")
				}
			}
			index, err := strconv.Atoi(segment)
			if err != nil || index >= len(value) {
				return nil, invalid("artifact selector array index is out of range")
			}
			current = value[index]
		default:
			return nil, invalid("artifact selector does not exist")
		}
	}
	return current, nil
}
