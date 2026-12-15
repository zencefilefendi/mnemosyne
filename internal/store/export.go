package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// ExportLog streams every event in log order with its leaf position, exact
// payload bytes and committed payload digest, all from one read snapshot,
// and returns that snapshot's project ID and tree head.
func (s *Store) ExportLog(ctx context.Context, fn func(LeafEvent) error) (string, TreeHead, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", TreeHead{}, err
	}
	defer tx.Rollback()
	projectID, err := projectIDTx(ctx, tx)
	if err != nil {
		return "", TreeHead{}, err
	}
	frontier, err := loadFrontier(ctx, tx)
	if err != nil {
		return "", TreeHead{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+ledgerEventColumns+", l.leaf_index FROM events e JOIN merkle_leaves l ON l.sequence = e.sequence ORDER BY l.leaf_index")
	if err != nil {
		return "", TreeHead{}, err
	}
	defer rows.Close()
	var next uint64
	for rows.Next() {
		var e ledgerEvent
		var index uint64
		if err := rows.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
			&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory,
			&e.Payload, &e.sha, &e.pruned, &index); err != nil {
			return "", TreeHead{}, err
		}
		if index != next {
			return "", TreeHead{}, fmt.Errorf("merkle leaves are not contiguous at %d: %w", index, model.ErrConflict)
		}
		next++
		if err := fn(LeafEvent{LeafIndex: index, Event: e.Event, PayloadSHA256: hex.EncodeToString(e.sha), Pruned: e.pruned != ""}); err != nil {
			return "", TreeHead{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return "", TreeHead{}, err
	}
	if next != frontier.Size {
		return "", TreeHead{}, fmt.Errorf("log has %d leaves but its head has %d: %w", next, frontier.Size, model.ErrConflict)
	}
	return projectID, TreeHead{Size: frontier.Size, Root: frontier.Root()}, nil
}
