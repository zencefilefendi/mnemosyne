package store

import (
	"context"
	"fmt"
)

// Keep original bytes readable even when SQLite cannot interpret them. CASE
// short-circuits before json_tree for invalid or excessively deep documents.
// Compare decoded member names within each object, never across siblings.
// Explicit TEXT avoids SQLite interpreting a JSON-looking BLOB as JSONB.
const projectionIssueSQL = `CASE
 WHEN NOT json_valid(CAST(payload AS TEXT)) THEN 'unsupported_json'
 WHEN EXISTS (SELECT 1 FROM json_tree(CAST(payload AS TEXT))
              WHERE typeof(key) = 'text' GROUP BY parent,key HAVING count(*) > 1)
 THEN 'duplicate_json_key' END`

// SQL NULL means raw-only evidence. JSON null remains the text 'null'.
const projectionBodySQL = `CASE WHEN (` + projectionIssueSQL + `) IS NOT NULL THEN NULL
 WHEN harness = 'omp' AND json_type(CAST(payload AS TEXT),'$.event') = 'object'
 AND json_extract(CAST(payload AS TEXT),'$.type') IS NULL THEN json_extract(CAST(payload AS TEXT),'$.event')
 ELSE CAST(payload AS TEXT) END`

// ProjectionIssues is a diagnostic, not a database integrity failure.
func (s *Store) ProjectionIssues(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectionIssueSQL+` AS issue, count(*) FROM events GROUP BY issue`)
	if err != nil {
		return nil, fmt.Errorf("check evidence projections: %w", err)
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var issue *string
		var n int64
		if err := rows.Scan(&issue, &n); err != nil {
			return nil, fmt.Errorf("read projection issue: %w", err)
		}
		if issue != nil {
			counts[*issue] = n
		}
	}
	return counts, rows.Err()
}
