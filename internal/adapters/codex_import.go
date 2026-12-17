package adapters

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Codex keeps each thread as a rollout under <codex home>/sessions/YYYY/MM/DD
// (codex-rs RolloutLine: {timestamp, type, payload}). Import reconstructs
// the events Codex's hooks produce, so actions, analyses and cost read
// imported threads exactly like captured ones.

// CodexRollout is one rollout and the working directory it ran in.
type CodexRollout struct {
	Path string
	Cwd  string
}

type codexRolloutLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// FindCodexRollouts lists rollouts (live and archived) whose thread ran at
// or below root.
func FindCodexRollouts(codexHome, root string) ([]CodexRollout, error) {
	var out []CodexRollout
	for _, dir := range []string{"sessions", "archived_sessions"} {
		base := filepath.Join(codexHome, dir)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return filepath.SkipDir
				}
				return err
			}
			name := d.Name()
			if !d.Type().IsRegular() || !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
				return nil
			}
			if cwd := codexRolloutCwd(path); cwd != "" && geminiWithin(cwd, root) {
				out = append(out, CodexRollout{Path: path, Cwd: cwd})
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// codexRolloutCwd reads the thread's working directory from session_meta.
func codexRolloutCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	line, _ := bufio.NewReaderSize(io.LimitReader(f, 4<<20), 1<<16).ReadBytes('\n')
	var l codexRolloutLine
	var meta struct {
		Cwd string `json:"cwd"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "session_meta" || json.Unmarshal(l.Payload, &meta) != nil {
		return ""
	}
	return meta.Cwd
}

type codexCall struct {
	id, name, at string
	input        json.RawMessage
	output       string
	outputAt     string
	hasOutput    bool
}

// ReadCodexRollout reconstructs one Codex thread: user prompts (the
// UserMessage items, not the context Codex injects as user-role messages),
// tool calls with their call IDs, inputs and outputs (failure and exit code
// from the matching completed item, when Codex recorded one), and per
// response usage. Assistant messages, reasoning, developer and base
// instructions are never imported.
func ReadCodexRollout(path string) (Transcript, error) {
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
	type outcome struct {
		failed     *bool
		exitCode   *int
		durationMS *float64
		nested     *codexCall // set for items with no response_item call
	}
	calls := map[string]*codexCall{}
	var order []string
	outcomes := map[string]outcome{}
	provider := ""
	usage := map[string]bool{}
	turnModels := map[string]string{}
	lastModel := ""
	add := func(in model.Input, at string) {
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
			return
		}
		in.Harness, in.AdapterVersion, in.ReceivedAt, in.SourceTimestamp = "codex", ImportAdapterVersion, at, at
		t.Inputs = append(t.Inputs, in)
		if t.First == "" || Before(at, t.First) {
			t.First = at
		}
		if t.Last == "" || Before(t.Last, at) {
			t.Last = at
		}
	}
	event := func(fields map[string]any) []byte {
		fields["session_id"] = t.SourceSessionID
		data, _ := json.Marshal(fields)
		return data
	}
	reader := bufio.NewReaderSize(io.LimitReader(f, maxHarvestBytes), 1<<20)
	for {
		line, readErr := reader.ReadBytes('\n')
		var l codexRolloutLine
		if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &l) == nil {
			switch l.Type {
			case "session_meta":
				var meta struct {
					ID            string `json:"id"`
					SessionID     string `json:"session_id"`
					ModelProvider string `json:"model_provider"`
				}
				if json.Unmarshal(l.Payload, &meta) == nil && t.SourceSessionID == "" {
					t.SourceSessionID, provider = first(meta.SessionID, meta.ID), meta.ModelProvider
				}
			case "response_item":
				var item struct {
					Type      string          `json:"type"`
					CallID    string          `json:"call_id"`
					Name      string          `json:"name"`
					Namespace string          `json:"namespace"`
					Arguments string          `json:"arguments"`
					Input     *string         `json:"input"`
					Output    json.RawMessage `json:"output"`
				}
				if json.Unmarshal(l.Payload, &item) != nil || item.CallID == "" {
					break
				}
				switch item.Type {
				case "function_call", "custom_tool_call":
					if calls[item.CallID] != nil {
						break
					}
					c := &codexCall{id: item.CallID, name: codexHookToolName(item.Namespace, item.Name), at: l.Timestamp}
					if item.Type == "function_call" && json.Valid([]byte(item.Arguments)) {
						c.input = json.RawMessage(item.Arguments)
						if c.name == "exec_command" && item.Namespace == "" {
							c.name, c.input = "Bash", codexExecCommandInput(c.input)
						}
					} else if item.Input != nil {
						c.input, _ = json.Marshal(map[string]string{"input": *item.Input})
					} else {
						c.input, _ = json.Marshal(map[string]string{"arguments": item.Arguments})
					}
					calls[item.CallID] = c
					order = append(order, item.CallID)
				case "function_call_output", "custom_tool_call_output":
					if c := calls[item.CallID]; c != nil && !c.hasOutput {
						c.output, c.outputAt, c.hasOutput = codexOutputText(item.Output), l.Timestamp, true
					}
				}
			case "event_msg":
				var ev struct {
					Type string `json:"type"`
					Item struct {
						Type      string          `json:"type"`
						ID        string          `json:"id"`
						Content   json.RawMessage `json:"content"`
						Status    string          `json:"status"`
						ExitCode  *int            `json:"exit_code"`
						Source    string          `json:"source"`
						Command   []string        `json:"command"`
						Cwd       string          `json:"cwd"`
						Output    *string         `json:"aggregated_output"`
						Server    string          `json:"server"`
						Tool      string          `json:"tool"`
						Arguments json.RawMessage `json:"arguments"`
						Duration  struct {
							Secs  *int64 `json:"secs"`
							Nanos *int64 `json:"nanos"`
						} `json:"duration"`
						Result struct {
							IsError *bool           `json:"isError"`
							Content json.RawMessage `json:"content"`
						} `json:"result"`
					} `json:"item"`
					StartedAtMS   int64 `json:"started_at_ms"`
					CompletedAtMS int64 `json:"completed_at_ms"`
				}
				if json.Unmarshal(l.Payload, &ev) != nil || ev.Type != "item_completed" {
					break
				}
				switch ev.Item.Type {
				case "UserMessage":
					text := geminiText(ev.Item.Content)
					if text == "" || ev.Item.ID == "" {
						break
					}
					t.Prompts++
					add(model.Input{Type: "UserPromptSubmit", SourceEventID: "prompt:" + ev.Item.ID,
						Payload: event(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": text})}, l.Timestamp)
				case "McpToolCall", "CommandExecution":
					o := outcome{exitCode: ev.Item.ExitCode, failed: ev.Item.Result.IsError}
					if ev.Item.Status == "failed" {
						failed := true
						o.failed = &failed
					}
					if o.failed == nil && ev.Item.ExitCode != nil {
						failed := *ev.Item.ExitCode != 0
						o.failed = &failed
					}
					// A unified-exec startup item's duration covers the launch,
					// not the command, so only MCP calls report one.
					if d := ev.Item.Duration; ev.Item.Type == "McpToolCall" && d.Secs != nil && d.Nanos != nil && *d.Secs >= 0 && *d.Nanos >= 0 {
						ms := float64(*d.Secs)*1e3 + float64(*d.Nanos)/1e6
						o.durationMS = &ms
					}
					// Code mode runs the tools its script calls as nested calls
					// (call IDs "exec-<uuid>") that leave no response_item: only
					// this item records them. A user's own shell command and
					// writes to a running process are not agent tool calls.
					switch ev.Item.Source {
					case "user_shell", "userShell", "unified_exec_interaction", "unifiedExecInteraction":
					default:
						c := &codexCall{id: ev.Item.ID, at: codexMillis(ev.StartedAtMS, l.Timestamp),
							outputAt: codexMillis(ev.CompletedAtMS, l.Timestamp), hasOutput: true}
						if ev.Item.Type == "CommandExecution" {
							c.name = "Bash"
							c.input, _ = json.Marshal(map[string]any{"command": codexShellScript(ev.Item.Command), "cwd": ev.Item.Cwd})
							if ev.Item.Output != nil {
								c.output = *ev.Item.Output
							}
						} else {
							c.name = codexHookToolName("mcp__"+ev.Item.Server, codexToolNameChars(ev.Item.Tool))
							c.input = ev.Item.Arguments
							if !json.Valid(c.input) {
								c.input = json.RawMessage("{}")
							}
							c.output = codexOutputText(ev.Item.Result.Content)
						}
						o.nested = c
					}
					outcomes[ev.Item.ID] = o
				}
			case "turn_context":
				var tc struct {
					TurnID string `json:"turn_id"`
					Model  string `json:"model"`
				}
				if json.Unmarshal(l.Payload, &tc) == nil && tc.Model != "" {
					turnModels[tc.TurnID], lastModel = tc.Model, tc.Model
				}
			case "token_usage_record":
				var r struct {
					ResponseID string          `json:"response_id"`
					Model      string          `json:"model"`
					TurnID     string          `json:"turn_id"`
					ThreadID   string          `json:"thread_id"`
					Usage      json.RawMessage `json:"usage"`
				}
				if json.Unmarshal(l.Payload, &r) != nil || r.ResponseID == "" || usage[r.ResponseID] || len(r.Usage) == 0 || r.Usage[0] != '{' {
					break
				}
				var compact bytes.Buffer
				if json.Compact(&compact, r.Usage) != nil {
					break
				}
				usage[r.ResponseID] = true
				t.Responses++
				u := codexUsage{Type: CodexUsageType, ResponseID: r.ResponseID, Model: r.Model, Provider: provider,
					TurnID: r.TurnID, ThreadID: r.ThreadID, Timestamp: l.Timestamp, Usage: compact.Bytes()}
				if u.Model == "" {
					if m := first(turnModels[r.TurnID], lastModel); m != "" {
						u.Model, u.ModelSource = m, "turn_context"
					}
				}
				payload, _ := json.Marshal(u)
				add(model.Input{Type: CodexUsageType, SourceEventID: r.ResponseID, TurnID: r.TurnID, Payload: payload}, l.Timestamp)
			}
		}
		if readErr != nil {
			break
		}
	}
	for id, o := range outcomes {
		if o.nested != nil && calls[id] == nil {
			calls[id] = o.nested
			order = append(order, id)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return Before(calls[order[i]].at, calls[order[j]].at) })
	for _, id := range order {
		c := calls[id]
		t.ToolCalls++
		add(model.Input{Type: "PreToolUse", SourceEventID: "call:" + id, ToolCallID: id, ToolName: c.name,
			Payload: event(map[string]any{"hook_event_name": "PreToolUse", "tool_use_id": id, "tool_name": c.name, "tool_input": c.input})}, c.at)
		if !c.hasOutput {
			continue
		}
		response := map[string]any{"content": []map[string]string{{"type": "text", "text": c.output}}}
		if o, ok := outcomes[id]; ok {
			if o.failed != nil {
				response["isError"] = *o.failed
			}
			if o.exitCode != nil {
				response["exit_code"] = *o.exitCode
			}
		}
		post := map[string]any{"hook_event_name": "PostToolUse", "tool_use_id": id, "tool_name": c.name,
			"tool_input": c.input, "tool_response": response}
		if o, ok := outcomes[id]; ok && o.durationMS != nil {
			post["duration_ms"] = *o.durationMS
		}
		add(model.Input{Type: "PostToolUse", SourceEventID: "result:" + id, ToolCallID: id, ToolName: c.name,
			Payload: event(post)}, c.outputAt)
	}
	for i := range t.Inputs {
		t.Inputs[i].SourceSessionID = t.SourceSessionID
	}
	sort.SliceStable(t.Inputs, func(i, j int) bool { return Before(t.Inputs[i].ReceivedAt, t.Inputs[j].ReceivedAt) })
	return t, nil
}

// codexHookToolName names a tool as Codex hooks do (codex-rs
// tools/handlers/mcp.rs join_tool_name): namespace without trailing
// underscores, "__", then the name without leading ones.
func codexHookToolName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return strings.TrimRight(namespace, "_") + "__" + strings.TrimLeft(name, "_")
}

// codexToolNameChars keeps the characters a model-visible tool name may
// hold; Codex replaces the rest (an MCP tool "a.b" is called as "a_b").
func codexToolNameChars(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, name)
}

// codexExecCommandInput presents exec_command arguments as Codex's hook does
// ({"command": cmd}), keeping its other arguments.
func codexExecCommandInput(args json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return args
	}
	if cmd, ok := fields["cmd"]; ok {
		if _, taken := fields["command"]; !taken {
			delete(fields, "cmd")
			fields["command"] = cmd
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return args
	}
	return out
}

// codexShellScript recovers the script from the argv Codex launched: a
// shell run with -c or -lc and one script; anything else is joined.
func codexShellScript(argv []string) string {
	if len(argv) == 3 && (argv[1] == "-c" || argv[1] == "-lc") {
		switch filepath.Base(argv[0]) {
		case "bash", "zsh", "sh", "dash", "ksh", "fish", "pwsh", "powershell":
			return argv[2]
		}
	}
	return strings.Join(argv, " ")
}

// codexMillis renders a Unix millisecond time as the rollout's timestamps
// are written, or returns fallback when there is none.
func codexMillis(ms int64, fallback string) string {
	if ms <= 0 {
		return fallback
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// codexOutputText renders a tool output: a string, or content items' text.
func codexOutputText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var items []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	texts := make([]string, 0, len(items))
	for _, it := range items {
		if it.Text != "" {
			texts = append(texts, it.Text)
		}
	}
	return strings.Join(texts, "\n")
}
