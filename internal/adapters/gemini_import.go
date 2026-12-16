package adapters

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Gemini CLI keeps each conversation as a chat recording under
// <gemini dir>/tmp/<project>/chats/session-*.jsonl (Gemini CLI 0.6x; older
// versions wrote session-*.json). <project> is the short ID that
// projects.json assigns to the project path, or, in older versions, the
// SHA-256 of the path.

// GeminiRecording is one recording file and the project directory it
// belongs to.
type GeminiRecording struct {
	Path string
	Cwd  string
}

// FindGeminiRecordings lists the recordings of every project at or below
// root, newest file last.
func FindGeminiRecordings(geminiDir, root string) ([]GeminiRecording, error) {
	var registry struct {
		Projects map[string]string `json:"projects"`
	}
	if data, err := os.ReadFile(filepath.Join(geminiDir, "projects.json")); err == nil {
		if err := json.Unmarshal(data, &registry); err != nil {
			return nil, fmt.Errorf("%w: projects.json: %v", model.ErrInvalid, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	dirs := map[string]string{} // recording directory -> project path
	for path, slug := range registry.Projects {
		if !geminiWithin(path, root) || slug == "" || strings.ContainsAny(slug, `/\`) || slug == "." || slug == ".." {
			continue
		}
		dirs[filepath.Join(geminiDir, "tmp", slug, "chats")] = path
	}
	for _, path := range []string{root, resolved(root)} {
		sum := sha256.Sum256([]byte(path))
		dirs[filepath.Join(geminiDir, "tmp", hex.EncodeToString(sum[:]), "chats")] = path
	}
	var out []GeminiRecording
	for dir, cwd := range dirs {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || !strings.HasPrefix(name, "session-") || !(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".json")) {
				continue
			}
			out = append(out, GeminiRecording{Path: filepath.Join(dir, name), Cwd: cwd})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// geminiWithin matches registry paths, which Gemini CLI stores normalized
// (and resolved), against the selected directory either way.
func geminiWithin(path, root string) bool {
	return within(path, root) || within(resolved(path), resolved(root))
}

// within reports whether path is dir or below it. The root contains
// everything: a separator-suffix test would make it "//" and match nothing.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type geminiToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Args      json.RawMessage `json:"args"`
	Result    json.RawMessage `json:"result"`
	Status    string          `json:"status"`
	Timestamp string          `json:"timestamp"`
	Display   json.RawMessage `json:"resultDisplay"`
}

type geminiMessage struct {
	ID        string           `json:"id"`
	Type      string           `json:"type"`
	Timestamp string           `json:"timestamp"`
	Content   json.RawMessage  `json:"content"`
	Model     string           `json:"model"`
	Tokens    json.RawMessage  `json:"tokens"`
	ToolCalls []geminiToolCall `json:"toolCalls"`
}

// ReadGeminiRecording reconstructs one Gemini CLI conversation as the
// events its hooks would have produced: user prompts (text only), tool
// calls with their real call IDs, and usage. Model replies and thoughts are
// not imported, the boundary live capture keeps.
func ReadGeminiRecording(path string) (Transcript, error) {
	t := Transcript{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		return t, err
	}
	t.Modified = info.ModTime()
	f, err := os.Open(path)
	if err != nil {
		return t, err
	}
	defer f.Close()
	order := []string{}
	latest := map[string]geminiMessage{}
	keep := func(m geminiMessage) {
		if m.ID == "" || (m.Type != "user" && m.Type != "gemini") {
			return
		}
		if _, seen := latest[m.ID]; !seen {
			order = append(order, m.ID)
		}
		latest[m.ID] = m
	}
	if strings.HasSuffix(path, ".json") {
		var whole struct {
			SessionID string          `json:"sessionId"`
			Messages  []geminiMessage `json:"messages"`
		}
		data, err := io.ReadAll(io.LimitReader(f, maxHarvestBytes))
		if err != nil {
			return t, err
		}
		if err := json.Unmarshal(data, &whole); err != nil {
			return t, fmt.Errorf("%w: recording: %v", model.ErrInvalid, err)
		}
		t.SourceSessionID = whole.SessionID
		for _, m := range whole.Messages {
			keep(m)
		}
	} else {
		reader := bufio.NewReaderSize(io.LimitReader(f, maxHarvestBytes), 1<<20)
		for {
			line, err := reader.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				var head struct {
					SessionID string `json:"sessionId"`
				}
				if t.SourceSessionID == "" && json.Unmarshal(line, &head) == nil {
					t.SourceSessionID = head.SessionID
				}
				var m geminiMessage
				if json.Unmarshal(line, &m) == nil {
					keep(m) // metadata and $set records have no message id or type
				}
			}
			if err != nil {
				break
			}
		}
	}
	add := func(in model.Input, at string) {
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
			return
		}
		in.Harness, in.AdapterVersion, in.SourceSessionID, in.ReceivedAt, in.SourceTimestamp = "gemini", ImportAdapterVersion, t.SourceSessionID, at, at
		t.Inputs = append(t.Inputs, in)
		if t.First == "" || Before(at, t.First) {
			t.First = at
		}
		if t.Last == "" || Before(t.Last, at) {
			t.Last = at
		}
	}
	event := func(fields map[string]any) []byte {
		data, _ := json.Marshal(fields)
		return data
	}
	calls := map[string]bool{} // a call ID is one action, whichever message lists it
	for _, id := range order {
		m := latest[id]
		switch m.Type {
		case "user":
			text := geminiText(m.Content)
			if text == "" {
				continue
			}
			t.Prompts++
			add(model.Input{Type: "BeforeAgent", SourceEventID: "prompt:" + id, Payload: event(map[string]any{
				"hook_event_name": "BeforeAgent", "session_id": t.SourceSessionID, "prompt": text, "timestamp": m.Timestamp})}, m.Timestamp)
		case "gemini":
			for _, call := range m.ToolCalls {
				if call.ID == "" || call.Name == "" || calls[call.ID] {
					continue
				}
				calls[call.ID] = true
				at := first(call.Timestamp, m.Timestamp)
				args := call.Args
				if len(args) == 0 {
					args = json.RawMessage("null")
				}
				t.ToolCalls++
				add(model.Input{Type: "BeforeTool", SourceEventID: "call:" + call.ID, ToolCallID: call.ID, ToolName: call.Name,
					Payload: event(map[string]any{"hook_event_name": "BeforeTool", "session_id": t.SourceSessionID, "tool_name": call.Name,
						"tool_input": args, "timestamp": at})}, at)
				if call.Status == "" || call.Status == "executing" || call.Status == "scheduled" || call.Status == "validating" {
					continue // no result recorded
				}
				response := map[string]any{}
				output, failure := geminiToolResult(call.Result)
				if output == "" {
					output = geminiText(call.Display)
				}
				response["llmContent"] = output
				if call.Status != "success" {
					if failure == "" {
						failure = call.Status
					}
					response["error"] = map[string]any{"type": call.Status, "message": failure}
				}
				add(model.Input{Type: "AfterTool", SourceEventID: "result:" + call.ID, ToolCallID: call.ID, ToolName: call.Name,
					Payload: event(map[string]any{"hook_event_name": "AfterTool", "session_id": t.SourceSessionID, "tool_name": call.Name,
						"tool_input": args, "tool_response": response, "timestamp": at})}, at)
			}
			if len(m.Tokens) > 0 && m.Tokens[0] == '{' {
				var tokens bytes.Buffer
				if json.Compact(&tokens, m.Tokens) == nil {
					t.Responses++
					payload, _ := json.Marshal(geminiUsage{Type: GeminiUsageType, MessageID: id, Model: m.Model, Timestamp: m.Timestamp, Tokens: tokens.Bytes()})
					add(model.Input{Type: GeminiUsageType, SourceEventID: id, Payload: payload}, m.Timestamp)
				}
			}
		}
	}
	sort.SliceStable(t.Inputs, func(i, j int) bool { return Before(t.Inputs[i].ReceivedAt, t.Inputs[j].ReceivedAt) })
	return t, nil
}

// geminiText renders message content as text: a string, or the text of
// parts ([{text}]). Anything else (inline data, function calls) is dropped.
func geminiText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	texts := []string{}
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// geminiToolResult reads a recorded tool result (function response parts):
// its output text and, for a failed call, the error text.
func geminiToolResult(raw json.RawMessage) (output, failure string) {
	var parts []struct {
		Text             string `json:"text"`
		FunctionResponse *struct {
			Response map[string]json.RawMessage `json:"response"`
		} `json:"functionResponse"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return "", ""
	}
	texts := []string{}
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
		if p.FunctionResponse == nil {
			continue
		}
		if s := geminiText(p.FunctionResponse.Response["output"]); s != "" {
			texts = append(texts, s)
		} else if rest, err := json.Marshal(p.FunctionResponse.Response); err == nil && len(p.FunctionResponse.Response) > 0 && p.FunctionResponse.Response["error"] == nil {
			texts = append(texts, string(rest))
		}
		if s := geminiText(p.FunctionResponse.Response["error"]); s != "" && failure == "" {
			failure = s
		}
	}
	return strings.Join(texts, "\n"), failure
}
