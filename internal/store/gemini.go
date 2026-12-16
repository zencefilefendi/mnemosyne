package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Gemini CLI tool hooks carry no call ID: BeforeTool and AfterTool name the
// tool and repeat its input. A BeforeTool takes the next ordinal of its
// (tool, input) fingerprint in the conversation; an AfterTool finishes the
// latest start of that fingerprint that has no result yet. A call that never
// reports a result (cancelled, crashed) therefore stays open instead of
// shifting every later identical call onto the wrong result. Sequential calls
// pair exactly; parallel calls with identical inputs are interchangeable.
const geminiCallsIndex = `CREATE INDEX events_gemini_calls ON events(source_session_id, type, tool_call_id) WHERE harness = 'gemini';`

func geminiFingerprint(toolName string, payload []byte) string {
	var event struct {
		ToolInput json.RawMessage `json:"tool_input"`
	}
	json.Unmarshal(payload, &event)
	var input bytes.Buffer
	if len(event.ToolInput) == 0 || json.Compact(&input, event.ToolInput) != nil {
		input.WriteString("null")
	}
	sum := sha256.Sum256(append(append([]byte(toolName), 0), input.Bytes()...))
	return hex.EncodeToString(sum[:12])
}

// geminiCallID assigns the call ID inside the event's transaction.
func geminiCallID(ctx context.Context, tx *sql.Tx, source, eventType, toolName string, payload []byte) (string, error) {
	prefix := "gemini:" + geminiFingerprint(toolName, payload) + ":"
	// A range over the prefix (":" + 1 is ";") uses the partial index.
	upper := prefix[:len(prefix)-1] + ";"
	if eventType == "AfterTool" {
		var open string
		err := tx.QueryRowContext(ctx, `SELECT b.tool_call_id FROM events b WHERE b.harness = 'gemini' AND b.source_session_id = ?
 AND b.type = 'BeforeTool' AND b.tool_call_id >= ? AND b.tool_call_id < ?
 AND NOT EXISTS (SELECT 1 FROM events a WHERE a.harness = 'gemini' AND a.source_session_id = b.source_session_id
 AND a.type = 'AfterTool' AND a.tool_call_id = b.tool_call_id)
 ORDER BY b.sequence DESC LIMIT 1`, source, prefix, upper).Scan(&open)
		if err == nil {
			return open, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("pair gemini call: %w", err)
		}
		prefix += "after-" // a result without a recorded start
	}
	var n int64
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE harness = 'gemini' AND source_session_id = ? AND type = ?
 AND tool_call_id >= ? AND tool_call_id < ?`, source, eventType, prefix, prefix[:len(prefix)-1]+string(prefix[len(prefix)-1]+1)).Scan(&n)
	if err != nil {
		return "", fmt.Errorf("assign gemini call ordinal: %w", err)
	}
	return prefix + strconv.FormatInt(n, 10), nil
}

// approvalCallID gives a PermissionRequest the call ID of the start it
// asks about. Claude Code and Codex send PermissionRequest without
// tool_use_id (only tool_name and tool_input), so without this every
// permission prompt became an action of its own and the call it gated
// showed no approval. It joins the latest start of the same tool and input,
// in the same execution and agent, that has no result yet.
func approvalCallID(ctx context.Context, tx *sql.Tx, in model.Input) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT s.tool_call_id FROM events s
 WHERE s.session_id = ? AND s.harness = ? AND s.agent_id = ? AND s.type = 'PreToolUse' AND s.tool_name = ? AND s.tool_call_id <> ''
 AND json_extract(CAST(s.payload AS TEXT), '$.tool_input') IS json_extract(?, '$.tool_input')
 AND NOT EXISTS (SELECT 1 FROM events r WHERE r.session_id = s.session_id AND r.tool_call_id = s.tool_call_id
 AND r.type IN ('PostToolUse','PostToolUseFailure'))
 ORDER BY s.sequence DESC LIMIT 1`, in.SessionID, in.Harness, in.AgentID, in.ToolName, string(in.Payload)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil // nothing to join: it stays an observation of its own
	}
	if err != nil {
		return "", fmt.Errorf("join permission request: %w", err)
	}
	return id, nil
}
