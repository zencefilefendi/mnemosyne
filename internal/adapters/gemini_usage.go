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

// GeminiUsageType is the event type of one Gemini response's token usage,
// harvested from Gemini CLI's chat recording. Tool and agent hooks carry no
// usage, and AfterModel would repeat the whole request on every chunk.
const GeminiUsageType = "gemini_usage"

// geminiUsage is an allowlist: no message content, thoughts or tool data.
type geminiUsage struct {
	Type      string          `json:"type"`
	MessageID string          `json:"message_id"`
	Model     string          `json:"model,omitempty"`
	Timestamp string          `json:"timestamp,omitempty"`
	Tokens    json.RawMessage `json:"tokens"`
}

type geminiRecord struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Model     string          `json:"model"`
	Tokens    json.RawMessage `json:"tokens"`
}

// geminiCursor also remembers the file's identity: Gemini CLI may rewrite
// the recording atomically (a new inode), and a byte offset into another
// file would skip or misread records.
type geminiCursor struct {
	Path   string `json:"path"`
	Dev    uint64 `json:"dev"`
	Ino    uint64 `json:"ino"`
	Offset int64  `json:"offset"`
	// Provider caches what Codex names once, on a rollout's first line.
	Provider string `json:"provider,omitempty"`
	// Model is the latest turn_context model, for usage records that name
	// none and whose turn context was read by an earlier harvest.
	Model string `json:"model,omitempty"`
}

// HarvestGeminiUsage returns one usage observation per Gemini response with
// token counts. Records are append-only JSONL, and a message is appended
// again when its tokens arrive, so the last record of an ID wins. Legacy
// .json recordings are read whole. Commit stores the cursor; call it only
// after the inputs are stored. Message IDs deduplicate any re-read.
func HarvestGeminiUsage(transcript, cursorDir string) ([]model.Input, func() error, error) {
	noop := func() error { return nil }
	if transcript == "" {
		return nil, noop, nil
	}
	jsonl := strings.HasSuffix(transcript, ".jsonl")
	if !filepath.IsAbs(transcript) || (!jsonl && !strings.HasSuffix(transcript, ".json")) {
		return nil, noop, fmt.Errorf("%w: transcript path must be an absolute .jsonl or .json path", model.ErrInvalid)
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
	var dev, ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(st.Dev), uint64(st.Ino)
	}
	sum := sha256.Sum256([]byte(transcript))
	cursorPath := filepath.Join(cursorDir, "gemini-"+hex.EncodeToString(sum[:12])+".json")
	cursor := geminiCursor{Path: transcript, Dev: dev, Ino: ino}
	if data, err := os.ReadFile(cursorPath); err == nil && jsonl {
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
	order := []string{}
	latest := map[string]geminiRecord{}
	keep := func(r geminiRecord) {
		if r.Type != "gemini" || r.ID == "" || len(r.Tokens) == 0 || r.Tokens[0] != '{' {
			return
		}
		if _, seen := latest[r.ID]; !seen {
			order = append(order, r.ID)
		}
		latest[r.ID] = r
	}
	offset := cursor.Offset
	if jsonl {
		if _, err := f.Seek(cursor.Offset, io.SeekStart); err != nil {
			return nil, noop, err
		}
		reader := bufio.NewReaderSize(io.LimitReader(f, maxHarvestBytes), 1<<20)
		for {
			line, _ := reader.ReadBytes('\n')
			if len(line) == 0 || line[len(line)-1] != '\n' {
				break // Only complete lines advance the cursor.
			}
			offset += int64(len(line))
			if !bytes.Contains(line, []byte(`"tokens"`)) {
				continue
			}
			var r geminiRecord
			if json.Unmarshal(line, &r) == nil {
				keep(r)
			}
		}
	} else {
		var whole struct {
			Messages []geminiRecord `json:"messages"`
		}
		data, err := io.ReadAll(io.LimitReader(f, maxHarvestBytes))
		if err != nil {
			return nil, noop, err
		}
		if json.Unmarshal(data, &whole) == nil {
			for _, r := range whole.Messages {
				keep(r)
			}
		}
	}
	inputs := make([]model.Input, 0, len(order))
	for _, id := range order {
		r := latest[id]
		var tokens bytes.Buffer
		if json.Compact(&tokens, r.Tokens) != nil {
			continue
		}
		payload, err := json.Marshal(geminiUsage{Type: GeminiUsageType, MessageID: id, Model: r.Model, Timestamp: r.Timestamp, Tokens: tokens.Bytes()})
		if err != nil {
			return nil, noop, err
		}
		in := model.Input{Harness: "gemini", AdapterVersion: "1", Type: GeminiUsageType, SourceEventID: id, Payload: payload}
		if _, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
			in.SourceTimestamp = r.Timestamp
		}
		inputs = append(inputs, in)
	}
	commit := func() error {
		if !jsonl || offset == cursor.Offset {
			return nil
		}
		if err := os.MkdirAll(cursorDir, 0700); err != nil {
			return err
		}
		data, _ := json.Marshal(geminiCursor{Path: transcript, Dev: dev, Ino: ino, Offset: offset})
		return replaceFile(cursorPath, data)
	}
	return inputs, commit, nil
}
