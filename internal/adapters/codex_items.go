package adapters

import "encoding/json"

// codexItemEvent is a rollout event_msg; item_completed carries a finished
// item (codex-rs app-server-protocol ThreadItem, as the rollout spells it).
type codexItemEvent struct {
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

// codexOutcome is what a completed CommandExecution or McpToolCall item
// says about its call.
type codexOutcome struct {
	failed     *bool
	exitCode   *int
	durationMS *float64
	// call is the call as the item describes it, for calls no response_item
	// (or hook) presents: nil for the user's own shell commands and writes
	// to a running process, which are not agent tool calls.
	call *codexCall
}

// toolOutcome reads a CommandExecution or McpToolCall item; ts is the
// rollout line's time, used when the item has no times of its own.
func (ev codexItemEvent) toolOutcome(ts string) codexOutcome {
	o := codexOutcome{exitCode: ev.Item.ExitCode, failed: ev.Item.Result.IsError}
	if ev.Item.Status == "failed" {
		failed := true
		o.failed = &failed
	}
	if o.failed == nil && ev.Item.ExitCode != nil {
		failed := *ev.Item.ExitCode != 0
		o.failed = &failed
	}
	// A unified-exec startup item's duration covers the launch, not the
	// command, so only MCP calls report one.
	if d := ev.Item.Duration; ev.Item.Type == "McpToolCall" && d.Secs != nil && d.Nanos != nil && *d.Secs >= 0 && *d.Nanos >= 0 {
		ms := float64(*d.Secs)*1e3 + float64(*d.Nanos)/1e6
		o.durationMS = &ms
	}
	// Code mode runs the tools its script calls as nested calls (call IDs
	// "exec-<uuid>") that leave no response_item: only this item records them.
	switch ev.Item.Source {
	case "user_shell", "userShell", "unified_exec_interaction", "unifiedExecInteraction":
		return o
	}
	c := &codexCall{id: ev.Item.ID, at: codexMillis(ev.StartedAtMS, ts),
		outputAt: codexMillis(ev.CompletedAtMS, ts), hasOutput: true}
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
	o.call = c
	return o
}
