// Package ui serves a local, read-only web interface over one project.
//
// Recordings hold prompts, code and tool output, so the server is locked
// down by default: it binds to loopback, every API request must carry a
// random per-run token, the Host header must be a loopback name (DNS
// rebinding), responses forbid framing and external resources, and the
// database is opened read-only.
package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/analysis"
	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

//go:embed index.html
var indexHTML []byte

// Server is the HTTP handler for one project.
type Server struct {
	root  string
	token string
	nonce string
	open  func(context.Context) (*store.Store, error)
}

// New returns a server over the project at root with a fresh random token.
func New(root string) (*Server, error) {
	b := make([]byte, 40)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return &Server{root: root, token: hex.EncodeToString(b[:24]), nonce: hex.EncodeToString(b[24:]), open: func(ctx context.Context) (*store.Store, error) {
		return store.Open(ctx, root, false)
	}}, nil
}

// Token is the per-run secret the browser must present.
func (s *Server) Token() string { return s.token }

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authorized(r *http.Request) bool {
	token := r.Header.Get("X-Mnemo-Token")
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) == 1
}

// Handler returns the routed, guarded handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /api/project", s.api(s.project))
	mux.HandleFunc("GET /api/dashboard", s.api(s.dashboard))
	mux.HandleFunc("GET /api/sessions", s.api(s.sessions))
	mux.HandleFunc("GET /api/sessions/{id}/summary", s.api(s.summary))
	mux.HandleFunc("GET /api/sessions/{id}/timeline", s.api(s.timeline))
	mux.HandleFunc("GET /api/actions", s.api(s.actions))
	mux.HandleFunc("GET /api/actions/{id}", s.api(s.action))
	mux.HandleFunc("GET /api/loops", s.api(s.loops))
	mux.HandleFunc("GET /api/patterns", s.api(s.patterns))
	mux.HandleFunc("GET /api/errors", s.api(s.errors))
	mux.HandleFunc("GET /api/anomalies", s.api(s.anomalies))
	mux.HandleFunc("GET /api/targets", s.api(s.targets))
	mux.HandleFunc("GET /api/verify", s.api(s.verify))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+s.nonce+"'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "open the URL printed by mnemo ui (it carries the access token)", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Only the page's own script carries the nonce, so markup that slipped
	// in through recorded data could not run even if it reached the DOM.
	w.Write(bytes.Replace(indexHTML, []byte("<script>"), []byte(`<script nonce="`+s.nonce+`">`), 1))
}

type apiFunc func(context.Context, *store.Store, *http.Request) (any, error)

func (s *Server) api(fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		st, err := s.open(ctx)
		var value any
		if err == nil {
			value, err = fn(ctx, st, r)
			st.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, model.ErrNotFound):
				status = http.StatusNotFound
			case errors.Is(err, model.ErrInvalid):
				status = http.StatusBadRequest
			case errors.Is(err, model.ErrConflict):
				status = http.StatusConflict
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(value)
	}
}

func intParam(r *http.Request, name string, def int64) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: %w", name, model.ErrInvalid)
	}
	return n, nil
}

func (s *Server) project(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	p, err := st.Project(ctx)
	if err != nil {
		return nil, err
	}
	head, err := st.Head(ctx)
	return map[string]any{"project": p, "tree_size": head.Size, "root": head.RootHex()}, err
}

func (s *Server) sessions(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	limit, err := intParam(r, "limit", 200)
	if err != nil {
		return nil, err
	}
	return st.Sessions(ctx, int(min(limit, 10000)), r.URL.Query().Get("before"))
}

func (s *Server) summary(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	snapshot, err := st.SessionReport(ctx, report.Query{SessionID: r.PathValue("id"), IncludeUsage: true})
	if err != nil {
		return nil, err
	}
	catalog, err := cost.LoadCatalog("")
	if err != nil {
		return nil, err
	}
	return report.Summary{Snapshot: snapshot, Usage: cost.BuildReport(cost.ReportOptions{
		SessionID: snapshot.Execution.ID, ThroughSequence: snapshot.ThroughSequence, GroupBy: "agent", Basis: "standard",
	}, catalog, snapshot.UsageRecords)}, nil
}

func (s *Server) timeline(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	snapshot, err := st.SessionReport(ctx, report.Query{SessionID: r.PathValue("id"), IncludeEntries: true, IncludePreviews: true})
	if err != nil {
		return nil, err
	}
	after, err := intParam(r, "after", 0)
	if err != nil {
		return nil, err
	}
	out := report.Timeline{ProjectionVersion: snapshot.ProjectionVersion, SessionID: snapshot.Execution.ID, ThroughSequence: snapshot.ThroughSequence, Entries: []report.Entry{}, NextAfter: after}
	for _, e := range snapshot.Entries {
		if e.Sequence <= after {
			continue
		}
		if len(out.Entries) == 500 {
			out.HasMore = true
			break
		}
		out.Entries = append(out.Entries, e)
		out.NextAfter = e.Sequence
	}
	return out, nil
}

func (s *Server) actions(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	after, err := intParam(r, "after", 0)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	return st.Actions(ctx, model.ActionQuery{SessionID: q.Get("session"), ToolName: q.Get("tool"), Search: q.Get("search"), After: after, Limit: 100})
}

func (s *Server) action(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	return st.Action(ctx, r.PathValue("id"), model.ActionOptions{IncludeInput: true, IncludeOutput: true, OutputLimit: 65536})
}

func (s *Server) analysisInput(ctx context.Context, st *store.Store, r *http.Request) ([]analysis.Action, int64, error) {
	var sessions []string
	if id := r.URL.Query().Get("session"); id != "" {
		sessions = []string{id}
	}
	return st.AnalysisActions(ctx, sessions, 0)
}

func (s *Server) loops(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	actions, through, err := s.analysisInput(ctx, st, r)
	if err != nil {
		return nil, err
	}
	all := analysis.Loops(actions, 2, 6)
	return map[string]any{"through_sequence": through, "actions": len(actions), "struggles": all[:min(len(all), 100)], "total": len(all)}, nil
}

func (s *Server) patterns(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	actions, through, err := s.analysisInput(ctx, st, r)
	if err != nil {
		return nil, err
	}
	// The CLI's defaults: planning plumbing and inspection primitives are
	// not workflow steps; steps may be interleaved with up to 3 others.
	exclude := map[string]bool{"ToolSearch": true, "TodoWrite": true, "TodoRead": true, "mcp__ccd_turn__update_plan": true}
	for _, family := range analysis.Primitives {
		exclude[family] = true
	}
	all := analysis.Patterns(actions, 2, 5, 2, analysis.PatternOptions{ByFamily: true, Exclude: exclude, MaxGap: 3})
	return map[string]any{"through_sequence": through, "actions": len(actions), "patterns": all[:min(len(all), 50)], "total": len(all)}, nil
}

func (s *Server) errors(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	actions, through, err := s.analysisInput(ctx, st, r)
	if err != nil {
		return nil, err
	}
	all := analysis.Errors(actions)
	failures := 0
	for _, c := range all {
		failures += c.Count
	}
	return map[string]any{"through_sequence": through, "failures": failures, "clusters": all[:min(len(all), 50)], "total": len(all)}, nil
}

func (s *Server) anomalies(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	// Anomalies compare executions with each other: always the whole project.
	actions, through, err := st.AnalysisActions(ctx, nil, 0)
	if err != nil {
		return nil, err
	}
	return map[string]any{"through_sequence": through, "report": analysis.Anomalies(actions, 3.5)}, nil
}

func (s *Server) targets(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	actions, through, err := s.analysisInput(ctx, st, r)
	if err != nil {
		return nil, err
	}
	found := analysis.Targets(actions)
	scoped := false
	// A scope file at .mnemo/scope.json classifies targets in the UI.
	if data, err := os.ReadFile(s.root + "/.mnemo/scope.json"); err == nil {
		scope, err := analysis.ParseScope(data)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", model.ErrInvalid, err)
		}
		found, scoped = scope.Classify(found), true
	}
	return map[string]any{"through_sequence": through, "actions": len(actions), "targets": found, "scoped": scoped}, nil
}

func (s *Server) verify(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	v, err := st.Verify(ctx)
	if err != nil {
		return nil, err
	}
	checkpoints, _, err := checkpoint.Load(s.root)
	return map[string]any{"chain": v, "checkpoints": len(checkpoints), "note": "run mnemo verify for signature checks against your key"}, err
}
