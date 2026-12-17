package adapters

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// CodexUsageType is one model response's usage, harvested from the Codex
// rollout (the transcript its hooks name). Hooks themselves carry no usage.
const CodexUsageType = "codex_usage"

// CodexOutcomeType is how one tool call ended, harvested from the rollout's
// completed item: Codex's PostToolUse hook gives only the output text, so
// exit codes and failures are known only from there. It is an allowlist:
// the call's identity, name and input (which hooks also record), and its
// status, never its output.
const CodexOutcomeType = "codex_tool_outcome"

type codexToolOutcome struct {
	Type       string          `json:"type"`
	ToolUseID  string          `json:"tool_use_id"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolInput  json.RawMessage `json:"tool_input,omitempty"`
	ItemType   string          `json:"item_type"`
	Status     string          `json:"status,omitempty"`
	IsError    *bool           `json:"isError,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	DurationMS *float64        `json:"duration_ms,omitempty"`
	Timestamp  string          `json:"timestamp,omitempty"`
}

// codexUsage is an allowlist: identity and counters, never content.
type codexUsage struct {
	Type       string `json:"type"`
	ResponseID string `json:"response_id"`
	Model      string `json:"model,omitempty"`
	// ModelSource is "turn_context" when the record named no model and the
	// model Codex selected for its turn is used (codex 0.15x omits it).
	ModelSource string          `json:"model_source,omitempty"`
	Provider    string          `json:"model_provider,omitempty"`
	TurnID      string          `json:"turn_id,omitempty"`
	ThreadID    string          `json:"thread_id,omitempty"`
	Timestamp   string          `json:"timestamp,omitempty"`
	Usage       json.RawMessage `json:"usage"`
}

// Rollout lines are {timestamp, type, payload} (codex-rs RolloutLine).
// token_usage_record carries one completed response (TokenUsageRecord);
// session_meta, the first line, names the model provider.
type codexLine struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		ResponseID    string          `json:"response_id"`
		Model         string          `json:"model"`
		TurnID        string          `json:"turn_id"`
		Cwd           string          `json:"cwd"`
		ThreadID      string          `json:"thread_id"`
		Usage         json.RawMessage `json:"usage"`
		ModelProvider string          `json:"model_provider"`
	} `json:"payload"`
}

// HarvestCodexUsage returns one usage observation per response, and one
// outcome per completed agent tool call, recorded after the cursor. Like Gemini recordings, a rollout file may be replaced,
// so the cursor is keyed by the file's identity; response IDs deduplicate.
func HarvestCodexUsage(transcript, cursorDir string) ([]model.Input, func() error, error) {
	noop := func() error { return nil }
	if transcript == "" {
		return nil, noop, nil
	}
	if !filepath.IsAbs(transcript) || !strings.HasSuffix(transcript, ".jsonl") {
		return nil, noop, fmt.Errorf("%w: rollout path must be an absolute .jsonl path", model.ErrInvalid)
	}
	info, err := os.Lstat(transcript)
	if errors.Is(err, os.ErrNotExist) {
		return nil, noop, nil
	}
	if err != nil {
		return nil, noop, err
	}
	if !info.Mode().IsRegular() {
		return nil, noop, fmt.Errorf("%w: rollout is not a regular file", model.ErrInvalid)
	}
	var dev, ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(st.Dev), uint64(st.Ino)
	}
	sum := sha256.Sum256([]byte(transcript))
	cursorPath := filepath.Join(cursorDir, "codex-"+hex.EncodeToString(sum[:12])+".json")
	cursor := geminiCursor{Path: transcript, Dev: dev, Ino: ino}
	if data, err := os.ReadFile(cursorPath); err == nil {
		var stored geminiCursor
		if json.Unmarshal(data, &stored) == nil && stored.Path == transcript && stored.Dev == dev && stored.Ino == ino &&
			stored.Offset >= 0 && stored.Offset <= info.Size() {
			cursor = stored
		}
	}
	f, err := os.Open(transcript)
	if err != nil {
		return nil, noop, err
	}
	defer f.Close()
	// The provider is named once, in session_meta on the first line, which
	// also holds the session's instructions: read it once per file.
	provider := cursor.Provider
	if provider == "" {
		if first, err := bufio.NewReaderSize(io.LimitReader(f, 4<<20), 1<<16).ReadBytes('\n'); len(first) > 0 && (err == nil || err == io.EOF) {
			var meta codexLine
			if json.Unmarshal(first, &meta) == nil && meta.Type == "session_meta" {
				provider = meta.Payload.ModelProvider
			}
		}
	}
	if _, err := f.Seek(cursor.Offset, io.SeekStart); err != nil {
		return nil, noop, err
	}
	reader := bufio.NewReaderSize(io.LimitReader(f, maxHarvestBytes), 1<<20)
	offset := cursor.Offset
	order, outcomeOrder := []string{}, []string{}
	latest := map[string]codexUsage{}
	outcomes := map[string]codexToolOutcome{}
	turnModels := map[string]string{}
	lastModel := cursor.Model
	for {
		line, _ := reader.ReadBytes('\n')
		if len(line) == 0 || line[len(line)-1] != '\n' {
			break // Only complete lines advance the cursor.
		}
		offset += int64(len(line))
		if bytes.Contains(line, []byte(`"turn_context"`)) {
			var tc codexLine
			if json.Unmarshal(line, &tc) == nil && tc.Type == "turn_context" && tc.Payload.Model != "" {
				turnModels[tc.Payload.TurnID], lastModel = tc.Payload.Model, tc.Payload.Model
			}
			continue
		}
		if bytes.Contains(line, []byte(`"item_completed"`)) {
			var l struct {
				Timestamp string         `json:"timestamp"`
				Type      string         `json:"type"`
				Payload   codexItemEvent `json:"payload"`
			}
			if json.Unmarshal(line, &l) != nil || l.Type != "event_msg" || l.Payload.Type != "item_completed" || l.Payload.Item.ID == "" {
				continue
			}
			switch l.Payload.Item.Type {
			case "CommandExecution", "McpToolCall":
			default:
				continue
			}
			o := l.Payload.toolOutcome(l.Timestamp)
			if o.call == nil {
				continue // the user's own command, not an agent tool call
			}
			out := codexToolOutcome{Type: CodexOutcomeType, ToolUseID: o.call.id, ToolName: o.call.name, ToolInput: o.call.input,
				ItemType: l.Payload.Item.Type, Status: l.Payload.Item.Status, IsError: o.failed, ExitCode: o.exitCode,
				DurationMS: o.durationMS, Timestamp: o.call.outputAt}
			if _, seen := outcomes[o.call.id]; !seen {
				outcomeOrder = append(outcomeOrder, o.call.id)
			}
			outcomes[o.call.id] = out
			continue
		}
		if !bytes.Contains(line, []byte(`"token_usage_record"`)) {
			continue
		}
		var l codexLine
		if json.Unmarshal(line, &l) != nil || l.Type != "token_usage_record" || l.Payload.ResponseID == "" ||
			len(l.Payload.Usage) == 0 || l.Payload.Usage[0] != '{' {
			continue
		}
		var usage bytes.Buffer
		if json.Compact(&usage, l.Payload.Usage) != nil {
			continue
		}
		id := l.Payload.ResponseID
		if _, seen := latest[id]; !seen {
			order = append(order, id)
		}
		u := codexUsage{Type: CodexUsageType, ResponseID: id, Model: l.Payload.Model, Provider: provider,
			TurnID: l.Payload.TurnID, ThreadID: l.Payload.ThreadID, Timestamp: l.Timestamp, Usage: usage.Bytes()}
		if u.Model == "" {
			if m := first(turnModels[u.TurnID], lastModel); m != "" {
				u.Model, u.ModelSource = m, "turn_context"
			}
		}
		latest[id] = u
	}
	inputs := make([]model.Input, 0, len(order)+len(outcomeOrder))
	for _, id := range outcomeOrder {
		o := outcomes[id]
		payload, err := json.Marshal(o)
		if err != nil {
			return nil, noop, err
		}
		in := model.Input{Harness: "codex", AdapterVersion: "1", Type: CodexOutcomeType, SourceEventID: "outcome:" + id,
			ToolCallID: id, ToolName: o.ToolName, Payload: payload}
		if _, err := time.Parse(time.RFC3339Nano, o.Timestamp); err == nil {
			in.SourceTimestamp = o.Timestamp
		}
		inputs = append(inputs, in)
	}
	for _, id := range order {
		u := latest[id]
		payload, err := json.Marshal(u)
		if err != nil {
			return nil, noop, err
		}
		in := model.Input{Harness: "codex", AdapterVersion: "1", Type: CodexUsageType, SourceEventID: id, TurnID: u.TurnID, Payload: payload}
		if _, err := time.Parse(time.RFC3339Nano, u.Timestamp); err == nil {
			in.SourceTimestamp = u.Timestamp
		}
		inputs = append(inputs, in)
	}
	commit := func() error {
		if offset == cursor.Offset && provider == cursor.Provider && lastModel == cursor.Model {
			return nil
		}
		if err := os.MkdirAll(cursorDir, 0700); err != nil {
			return err
		}
		data, _ := json.Marshal(geminiCursor{Path: transcript, Dev: dev, Ino: ino, Offset: offset, Provider: provider, Model: lastModel})
		return replaceFile(cursorPath, data)
	}
	return inputs, commit, nil
}
