package adapters

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// ImportAdapterVersion marks sessions and events reconstructed from Claude
// Code transcripts rather than observed live by hooks.
const ImportAdapterVersion = "import-1"

// Transcript is one Claude Code conversation reconstructed as hook events.
type Transcript struct {
	Path            string        `json:"path"`
	SourceSessionID string        `json:"source_session_id"`
	Cwd             string        `json:"cwd"`
	First           string        `json:"first"`
	Last            string        `json:"last"`
	Modified        time.Time     `json:"modified"`
	Inputs          []model.Input `json:"-"`
	ToolCalls       int           `json:"tool_calls"`
	Prompts         int           `json:"prompts"`
	Responses       int           `json:"responses"`
}

type importLine struct {
	Type          string          `json:"type"`
	UUID          string          `json:"uuid"`
	Timestamp     string          `json:"timestamp"`
	SessionID     string          `json:"sessionId"`
	Cwd           string          `json:"cwd"`
	IsSidechain   bool            `json:"isSidechain"`
	IsMeta        bool            `json:"isMeta"`
	RequestID     string          `json:"requestId"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Message       struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		StopReason *string         `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
		Usage      json.RawMessage `json:"usage"`
	} `json:"message"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// hookPayload mirrors the fields Claude Code hooks send, so imported events
// project exactly like live ones. Imported marks provenance.
type hookPayload struct {
	HookEventName string          `json:"hook_event_name"`
	SessionID     string          `json:"session_id"`
	Cwd           string          `json:"cwd,omitempty"`
	AgentID       string          `json:"agent_id,omitempty"`
	Source        string          `json:"source,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	Prompt        string          `json:"prompt,omitempty"`
	ToolName      string          `json:"tool_name,omitempty"`
	ToolUseID     string          `json:"tool_use_id,omitempty"`
	ToolInput     json.RawMessage `json:"tool_input,omitempty"`
	ToolResponse  json.RawMessage `json:"tool_response,omitempty"`
	Error         string          `json:"error,omitempty"`
	Imported      bool            `json:"imported"`
	TranscriptRef string          `json:"transcript_uuid,omitempty"`
}

// blockText flattens tool_result content (a string or text blocks).
func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// ReadTranscript reconstructs hook events from one transcript. Main
// transcripts skip sidechain lines; a subagent transcript (agentID set)
// keeps them under that agent. Prompts, tool calls and results, and token
// usage are kept; system prompts, thinking and assistant text are not, the
// same boundary live capture keeps.
func ReadTranscript(path, agentID string) (Transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return Transcript{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Transcript{}, err
	}
	t := Transcript{Path: path, Modified: info.ModTime()}
	reader := bufio.NewReaderSize(f, 1<<20)
	tools := map[string]contentBlock{}
	usage := map[string]claudeUsage{}
	var usageOrder []string
	var usageAt = map[string]int{} // insertion point among events
	add := func(p hookPayload, sourceEventID, timestamp string) error {
		p.SessionID, p.Cwd, p.AgentID, p.Imported = t.SourceSessionID, t.Cwd, agentID, true
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		in, err := Normalize("claude", "", raw)
		if err != nil {
			return err
		}
		in.AdapterVersion, in.SourceEventID, in.ReceivedAt, in.WorkingDirectory = ImportAdapterVersion, sourceEventID, timestamp, t.Cwd
		in.SourceTimestamp = timestamp
		t.Inputs = append(t.Inputs, in)
		return nil
	}
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, []byte(`"sessionId"`)) {
			var l importLine
			if json.Unmarshal(line, &l) == nil && l.SessionID != "" && l.Timestamp != "" && (agentID != "" || !l.IsSidechain) {
				if _, err := time.Parse(time.RFC3339Nano, l.Timestamp); err == nil {
					if t.SourceSessionID == "" {
						t.SourceSessionID = l.SessionID
					}
					if t.Cwd == "" && l.Cwd != "" {
						t.Cwd = l.Cwd
					}
					if l.SessionID == t.SourceSessionID {
						if err := importLineEvents(&t, l, tools, usage, &usageOrder, usageAt, add); err != nil {
							return t, err
						}
					}
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return t, readErr
			}
			break
		}
	}
	// Usage last-block-wins per message, placed where the message first appeared.
	type placed struct {
		at int
		in model.Input
	}
	var extra []placed
	for _, id := range usageOrder {
		u := usage[id]
		payload, err := json.Marshal(u)
		if err != nil {
			return t, err
		}
		in := model.Input{Harness: "claude", AdapterVersion: ImportAdapterVersion, Type: ClaudeUsageType, SourceEventID: id,
			SourceSessionID: t.SourceSessionID, AgentID: agentID, WorkingDirectory: t.Cwd, Payload: payload, ReceivedAt: u.Timestamp, SourceTimestamp: u.Timestamp}
		extra = append(extra, placed{usageAt[id], in})
		t.Responses++
	}
	if len(extra) > 0 {
		merged := make([]model.Input, 0, len(t.Inputs)+len(extra))
		j := 0
		for i := 0; i <= len(t.Inputs); i++ {
			for j < len(extra) && extra[j].at == i {
				merged = append(merged, extra[j].in)
				j++
			}
			if i < len(t.Inputs) {
				merged = append(merged, t.Inputs[i])
			}
		}
		t.Inputs = merged
	}
	for _, in := range t.Inputs {
		if t.First == "" || Before(in.ReceivedAt, t.First) {
			t.First = in.ReceivedAt
		}
		if t.Last == "" || Before(t.Last, in.ReceivedAt) {
			t.Last = in.ReceivedAt
		}
	}
	return t, nil
}

// Before compares RFC 3339 timestamps chronologically. Comparing the strings
// is wrong when fractional digits differ: "…04.5Z" sorts before "…04Z".
func Before(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil {
		return a < b
	}
	return ta.Before(tb)
}

func importLineEvents(t *Transcript, l importLine, tools map[string]contentBlock, usage map[string]claudeUsage, order *[]string, at map[string]int,
	add func(hookPayload, string, string) error) error {
	switch l.Type {
	case "user":
		var prompt string
		if json.Unmarshal(l.Message.Content, &prompt) == nil {
			if l.IsMeta || strings.TrimSpace(prompt) == "" {
				return nil
			}
			t.Prompts++
			return add(hookPayload{HookEventName: "UserPromptSubmit", Prompt: prompt, TranscriptRef: l.UUID}, "prompt:"+l.UUID, l.Timestamp)
		}
		var blocks []contentBlock
		if json.Unmarshal(l.Message.Content, &blocks) != nil {
			return nil
		}
		for _, b := range blocks {
			if b.Type != "tool_result" || b.ToolUseID == "" {
				continue
			}
			call := tools[b.ToolUseID]
			p := hookPayload{ToolName: call.Name, ToolUseID: b.ToolUseID, ToolInput: call.Input, TranscriptRef: l.UUID}
			if b.IsError {
				p.HookEventName, p.Error = "PostToolUseFailure", blockText(b.Content)
			} else {
				p.HookEventName = "PostToolUse"
				// toolUseResult is the structured result hooks also receive.
				if len(l.ToolUseResult) > 0 && l.ToolUseResult[0] == '{' {
					p.ToolResponse = l.ToolUseResult
				} else {
					p.ToolResponse = b.Content
				}
			}
			if err := add(p, "result:"+b.ToolUseID, l.Timestamp); err != nil {
				return err
			}
		}
	case "assistant":
		if l.Message.ID != "" && len(l.Message.Usage) > 0 && l.Message.Usage[0] == '{' {
			var compact bytes.Buffer
			if json.Compact(&compact, l.Message.Usage) == nil {
				u := claudeUsage{Type: ClaudeUsageType, MessageID: l.Message.ID, RequestID: l.RequestID, Model: l.Message.Model,
					Timestamp: l.Timestamp, Sidechain: l.IsSidechain, Usage: compact.Bytes()}
				if l.Message.StopReason != nil {
					u.StopReason = *l.Message.StopReason
				}
				if _, seen := usage[u.MessageID]; !seen {
					*order = append(*order, u.MessageID)
					at[u.MessageID] = len(t.Inputs)
				} else {
					u.Timestamp = usage[u.MessageID].Timestamp // keep first appearance
				}
				usage[u.MessageID] = u
			}
		}
		var blocks []contentBlock
		if json.Unmarshal(l.Message.Content, &blocks) != nil {
			return nil
		}
		for _, b := range blocks {
			if b.Type != "tool_use" || b.ID == "" {
				continue
			}
			tools[b.ID] = b
			t.ToolCalls++
			if err := add(hookPayload{HookEventName: "PreToolUse", ToolName: b.Name, ToolUseID: b.ID, ToolInput: b.Input, TranscriptRef: l.UUID}, "call:"+b.ID, l.Timestamp); err != nil {
				return err
			}
		}
	}
	return nil
}

// FindTranscripts lists main transcripts under a Claude Code projects
// directory with their subagent transcripts (session/subagents/agent-ID.jsonl).
func FindTranscripts(projectsDir string) (map[string][]string, error) {
	mains, err := filepath.Glob(filepath.Join(projectsDir, "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(mains)
	out := map[string][]string{}
	for _, main := range mains {
		info, err := os.Lstat(main)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-*.jsonl"))
		sort.Strings(subs)
		out[main] = subs
	}
	return out, nil
}

// SubagentID extracts the agent ID from a subagent transcript name.
func SubagentID(path string) (string, error) {
	name := filepath.Base(path)
	if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
		return "", fmt.Errorf("not a subagent transcript: %s", name)
	}
	return strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl"), nil
}
