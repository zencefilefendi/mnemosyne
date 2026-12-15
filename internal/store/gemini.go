package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
)

// Gemini CLI tool hooks carry no call ID: BeforeTool and AfterTool name the
// tool and repeat its input. The k-th BeforeTool of one (tool, input) in a
// conversation pairs with the k-th AfterTool of the same (tool, input):
// exact for sequential calls, and parallel calls with identical inputs are
// interchangeable. The derived ID is "gemini:<fingerprint>:<k>".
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

// geminiCallID assigns the ordinal call ID inside the event's transaction.
func geminiCallID(ctx context.Context, tx *sql.Tx, source, eventType, toolName string, payload []byte) (string, error) {
	prefix := "gemini:" + geminiFingerprint(toolName, payload) + ":"
	var n int64
	// A range over the prefix (":" + 1 is ";") uses the partial index.
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE harness = 'gemini' AND source_session_id = ? AND type = ?
 AND tool_call_id >= ? AND tool_call_id < ?`, source, eventType, prefix, prefix[:len(prefix)-1]+";").Scan(&n)
	if err != nil {
		return "", fmt.Errorf("assign gemini call ordinal: %w", err)
	}
	return prefix + strconv.FormatInt(n, 10), nil
}
