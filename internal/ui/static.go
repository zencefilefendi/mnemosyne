package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

// StaticDashboard renders the dashboard as one self-contained HTML file: the
// page's own code plus the data, embedded as a JSON block (never as markup).
// Its policy forbids every network request, so a shared snapshot cannot
// fetch or send anything, and its script runs only under a fresh nonce.
func StaticDashboard(ctx context.Context, root string, days int, harness, version string) ([]byte, error) {
	st, err := store.Open(ctx, root, false)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	data, err := dashboardData(ctx, st, root, days, harness)
	if err != nil {
		return nil, err
	}
	p, err := st.Project(ctx)
	if err != nil {
		return nil, err
	}
	head, err := st.Head(ctx)
	if err != nil {
		return nil, err
	}
	v, err := st.Verify(ctx)
	if err != nil {
		return nil, err
	}
	heads, _, err := checkpoint.Load(root)
	if err != nil {
		return nil, err
	}
	snapshot := map[string]any{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"version":      version,
		"dashboard":    data,
		"project":      map[string]any{"project": p, "tree_size": head.Size, "root": head.RootHex()},
		"verify":       map[string]any{"chain": v, "checkpoints": len(heads)},
	}
	// json.Marshal escapes <, > and & so the block cannot close its tag.
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(b[:])
	policy := `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'nonce-` + nonce +
		`'; style-src 'unsafe-inline'; img-src data:; connect-src 'none'; base-uri 'none'; form-action 'none'">`
	page := bytes.Replace(indexHTML, []byte("<head>\n"), []byte("<head>\n"+policy+"\n"), 1)
	data2 := `<script id="mnemo-static" type="application/json">` + string(payload) + "</script>\n"
	page = bytes.Replace(page, []byte("<script>"), []byte(data2+`<script nonce="`+nonce+`">`), 1)
	return page, nil
}
