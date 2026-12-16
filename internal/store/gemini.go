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
