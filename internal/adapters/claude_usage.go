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
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// ClaudeUsageType is the event type of one assistant response's token usage,
// harvested from a Claude Code transcript. Hooks do not carry usage.
const ClaudeUsageType = "assistant_usage"

// Bound one harvest so a hook stays within its deadline on a huge backlog;
// the cursor resumes the remainder on the next Stop.
const maxHarvestBytes = 64 << 20

// claudeUsage is an allowlist: no message content, thinking, tool input or
// output crosses from the transcript into the database.
type claudeUsage struct {
	Type       string          `json:"type"`
	MessageID  string          `json:"message_id"`
	RequestID  string          `json:"request_id,omitempty"`
	Model      string          `json:"model,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
	Timestamp  string          `json:"timestamp,omitempty"`
	Sidechain  bool            `json:"is_sidechain"`
	Usage      json.RawMessage `json:"usage"`
}

type transcriptLine struct {
	Type        string `json:"type"`
	RequestID   string `json:"requestId"`
	Timestamp   string `json:"timestamp"`
	IsSidechain bool   `json:"isSidechain"`
	Message     struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		StopReason *string         `json:"stop_reason"`
		Usage      json.RawMessage `json:"usage"`
	} `json:"message"`
}

type usageCursor struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
}

// HarvestClaudeUsage reads complete transcript lines after the stored cursor
// and returns one usage observation per assistant message ID. Claude Code
// writes one line per content block, each repeating the message usage, so the
// last line of a message wins. Main transcripts skip sidechain lines, which
// belong to subagent transcripts. Commit returns the inputs' new cursor; call
// it only after the inputs are stored, so a failed write is retried.
func HarvestClaudeUsage(transcript, cursorDir string, subagent bool) ([]model.Input, func() error, error) {
	noop := func() error { return nil }
	if transcript == "" {
		return nil, noop, nil
	}
	if !filepath.IsAbs(transcript) || !strings.HasSuffix(transcript, ".jsonl") {
		return nil, noop, fmt.Errorf("%w: transcript path must be an absolute .jsonl path", model.ErrInvalid)
	}
	info, err := os.Lstat(transcript)
	if errors.Is(err, os.ErrNotExist) {
		return nil, noop, nil
	}
	if err != nil {
		return nil, noop, err
	}
	if !info.Mode().IsRegular() {
		return nil, noop, fmt.Errorf("%w: transcript is not a regular file", model.ErrInvalid)
	}
	sum := sha256.Sum256([]byte(transcript))
	cursorPath := filepath.Join(cursorDir, "claude-"+hex.EncodeToString(sum[:12])+".json")
	cursor := usageCursor{Path: transcript}
	if data, err := os.ReadFile(cursorPath); err == nil {
		var stored usageCursor
		if json.Unmarshal(data, &stored) == nil && stored.Path == transcript && stored.Offset >= 0 {
			cursor = stored
		}
	}
	if cursor.Offset > info.Size() {
		cursor.Offset = 0 // Rewritten or truncated transcript: start over; IDs deduplicate.
	}
	f, err := os.Open(transcript)
	if err != nil {
		return nil, noop, err
	}
	defer f.Close()
	if _, err := f.Seek(cursor.Offset, io.SeekStart); err != nil {
		return nil, noop, err
	}
	reader := bufio.NewReaderSize(io.LimitReader(f, maxHarvestBytes), 1<<20)
	offset := cursor.Offset
	order := []string{}
	latest := map[string]claudeUsage{}
	for {
		line, _ := reader.ReadBytes('\n')
		if len(line) == 0 || line[len(line)-1] != '\n' {
			break // Only complete lines advance the cursor.
		}
		offset += int64(len(line))
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var entry transcriptLine
		if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || entry.Message.ID == "" ||
			len(entry.Message.Usage) == 0 || entry.Message.Usage[0] != '{' || (entry.IsSidechain && !subagent) {
			continue
		}
		usage := claudeUsage{Type: ClaudeUsageType, MessageID: entry.Message.ID, RequestID: entry.RequestID,
			Model: entry.Message.Model, Timestamp: entry.Timestamp, Sidechain: entry.IsSidechain}
		if entry.Message.StopReason != nil {
			usage.StopReason = *entry.Message.StopReason
		}
		var compact bytes.Buffer
		if json.Compact(&compact, entry.Message.Usage) != nil {
			continue
		}
		usage.Usage = compact.Bytes()
		if _, seen := latest[usage.MessageID]; !seen {
			order = append(order, usage.MessageID)
		}
		latest[usage.MessageID] = usage
	}
	inputs := make([]model.Input, 0, len(order))
	for _, id := range order {
		usage := latest[id]
		payload, err := json.Marshal(usage)
		if err != nil {
			return nil, noop, err
		}
		in := model.Input{Harness: "claude", AdapterVersion: "1", Type: ClaudeUsageType, SourceEventID: id, Payload: payload}
		if _, err := time.Parse(time.RFC3339Nano, usage.Timestamp); err == nil {
			in.SourceTimestamp = usage.Timestamp
		}
		inputs = append(inputs, in)
	}
	commit := func() error {
		if offset == cursor.Offset {
			return nil
		}
		if err := os.MkdirAll(cursorDir, 0700); err != nil {
			return err
		}
		data, _ := json.Marshal(usageCursor{Path: transcript, Offset: offset})
		return replaceFile(cursorPath, data)
	}
	return inputs, commit, nil
}
