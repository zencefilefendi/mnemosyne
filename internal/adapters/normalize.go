package adapters

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Normalize indexes only explicit producer metadata. The unmodified JSON remains
// authoritative; unknown events are stored rather than guessed or discarded.
// Payload borrows raw; callers keep it unchanged until the store write returns.
func Normalize(harness, sessionID string, raw []byte) (model.Input, error) {
	in := model.Input{SessionID: sessionID, Harness: harness, AdapterVersion: "1"}
	if harness == "" {
		return in, fmt.Errorf("%w: harness is required", model.ErrInvalid)
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err != nil {
		return in, fmt.Errorf("%w: event JSON: %v", model.ErrInvalid, err)
	}
	if outer == nil {
		return in, fmt.Errorf("%w: event must be a JSON object", model.ErrInvalid)
	}
	in.Payload = raw
	event := outer
	// Also accept an explicit OMP transport envelope, without replacing raw data.
	if harness == "omp" && text(outer, "type") == "" {
		var nested map[string]json.RawMessage
		if json.Unmarshal(outer["event"], &nested) == nil && nested != nil {
			event = nested
			in.SourceSessionID = text(outer, "source_session_id")
			in.AgentID = text(outer, "agent_id")
			in.ParentAgentID = text(outer, "parent_agent_id")
			in.WorkingDirectory = text(outer, "cwd")
		}
	}
	in.Type = text(event, "type")
	in.SourceEventID = first(text(event, "event_id"), text(event, "eventId"))
	in.SourceTimestamp = text(event, "timestamp")
	if in.SourceTimestamp != "" {
		if _, err := time.Parse(time.RFC3339Nano, in.SourceTimestamp); err != nil {
			in.SourceTimestamp = ""
		}
	}
	in.HarnessVersion = text(outer, "harness_version")
	in.WorkingDirectory = first(text(event, "cwd"), in.WorkingDirectory)
	if harness == "codex" {
		in.Type = first(text(event, "hook_event_name"), in.Type)
		in.SourceSessionID = first(text(event, "session_id"), text(event, "thread_id"))
		in.AgentID = text(event, "agent_id")
		in.ParentAgentID = text(event, "parent_agent_id")
		in.TurnID = text(event, "turn_id")
		in.ToolCallID = text(event, "tool_use_id")
		in.ToolName = text(event, "tool_name")
		var item map[string]json.RawMessage
		if json.Unmarshal(event["item"], &item) == nil {
			switch text(item, "type") {
			case "command_execution", "mcp_tool_call", "web_search", "file_change", "collab_tool_call":
				in.ToolCallID = first(in.ToolCallID, text(item, "id"))
				in.ToolName = first(in.ToolName, text(item, "tool"))
			}
		}
	} else if harness == "claude" {
		in.Type = first(text(event, "hook_event_name"), in.Type)
		in.SourceSessionID = text(event, "session_id")
		in.AgentID = text(event, "agent_id")
		in.TurnID = text(event, "prompt_id")
		in.ToolCallID = text(event, "tool_use_id")
		in.ToolName = text(event, "tool_name")
	} else if harness == "opencode" {
		in.SourceSessionID = first(text(event, "sessionID"), in.SourceSessionID)
		in.ToolCallID = text(event, "callID")
		in.ToolName = text(event, "tool")
		in.TurnID = text(event, "messageID")
	} else if harness == "gemini" {
		// Gemini CLI hooks: Claude-like, but tool hooks carry no call ID; the
		// recorder derives one (store/gemini.go).
		in.Type = first(text(event, "hook_event_name"), in.Type)
		in.SourceSessionID = text(event, "session_id")
		in.ToolName = text(event, "tool_name")
	} else if harness == "omp" || harness == "pi" {
		in.SourceSessionID = first(text(event, "source_session_id"), text(event, "sessionId"), in.SourceSessionID)
		in.AgentID = first(text(event, "agent_id"), in.AgentID)
		in.ParentAgentID = first(text(event, "parent_agent_id"), in.ParentAgentID)
		in.TurnID = text(event, "turnId")
		in.ToolCallID = text(event, "toolCallId")
		in.ToolName = text(event, "toolName")
	}
	return in, nil
}

func text(object map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(object[key], &value)
	return value
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
