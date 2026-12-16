package ui

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/analysis"
	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/store"
	"github.com/zencefilefendi/mnemosyne/internal/witness"
)

// The project dashboard: one read of the whole project, aggregated for the
// landing page. Every figure is derived from the same analyses and cost
// accounting the CLI uses; nothing here is a separate model of the data.

type dayActivity struct {
	Day    string `json:"day"`
	OK     int    `json:"ok"`
	Failed int    `json:"failed"`
	Other  int    `json:"other"`
}

type toolUse struct {
	Tool   string `json:"tool"`
	Count  int    `json:"count"`
	Failed int    `json:"failed"`
}

type modelCost struct {
	Label     string             `json:"label"`
	Amounts   []cost.Amount      `json:"amounts"`
	Responses int                `json:"responses"`
	Tokens    cost.TokenSubtotal `json:"tokens"`
}

func (s *Server) dashboard(ctx context.Context, st *store.Store, r *http.Request) (any, error) {
	actions, through, err := st.AnalysisActions(ctx, nil, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"through_sequence": through}

	// Activity per day, and outcomes overall.
	days := map[string]*dayActivity{}
	tools := map[string]*toolUse{}
	harness := map[string]int{}
	failed, ok := 0, 0
	sessions := map[string]bool{}
	for _, a := range actions {
		sessions[a.SessionID] = true
		day := ""
		if t, err := time.Parse(time.RFC3339Nano, a.ReceivedAt); err == nil {
			day = t.UTC().Format("2006-01-02")
		}
		d := days[day]
		if d == nil {
			d = &dayActivity{Day: day}
			days[day] = d
		}
		tool := tools[a.Tool]
		if tool == nil {
			tool = &toolUse{Tool: a.Tool}
			tools[a.Tool] = tool
		}
		tool.Count++
		switch {
		case a.Failed:
			failed, d.Failed, tool.Failed = failed+1, d.Failed+1, tool.Failed+1
		case a.Succeeded:
			ok, d.OK = ok+1, d.OK+1
		default:
			d.Other++
		}
	}
	activity := make([]dayActivity, 0, len(days))
	for _, d := range days {
		if d.Day != "" {
			activity = append(activity, *d)
		}
	}
	sort.Slice(activity, func(i, j int) bool { return activity[i].Day < activity[j].Day })
	if len(activity) > 60 {
		activity = activity[len(activity)-60:]
	}
	top := make([]toolUse, 0, len(tools))
	for _, t := range tools {
		top = append(top, *t)
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].Count != top[j].Count {
			return top[i].Count > top[j].Count
		}
		return top[i].Tool < top[j].Tool
	})
	if len(top) > 8 {
		top = top[:8]
	}
	out["actions"] = map[string]int{"total": len(actions), "failed": failed, "succeeded": ok, "unknown": len(actions) - failed - ok}
	out["activity"] = activity
	out["tools"] = top

	// Executions by harness.
	for before := ""; ; {
		page, err := st.Sessions(ctx, 10000, before)
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			harness[row.Harness]++
		}
		if len(page) < 10000 {
			break
		}
		before = page[len(page)-1].ID
	}
	executions := 0
	for _, n := range harness {
		executions += n
	}
	out["executions"] = map[string]any{"total": executions, "with_actions": len(sessions), "by_harness": harness}

	// Cost by model, standard valuation (as mnemo report).
	catalog, err := cost.LoadCatalog("")
	if err != nil {
		return nil, err
	}
	snapshot, err := st.CostSnapshot(ctx, cost.Selection{ThroughSequence: through})
	if err != nil {
		return nil, err
	}
	rep := cost.BuildReport(cost.ReportOptions{ThroughSequence: through, GroupBy: "model", Basis: "standard"}, catalog, snapshot.Records)
	models := make([]modelCost, 0, len(rep.Groups))
	for _, g := range rep.Groups {
		label := g.Model
		if label == "" {
			label = "unknown model"
		}
		models = append(models, modelCost{Label: label, Amounts: g.Calculated, Responses: g.Coverage.Responses, Tokens: g.KnownTokens})
	}
	out["cost"] = map[string]any{"total": rep.Summary.Calculated, "coverage": rep.Summary.Coverage, "by_model": models,
		"assumptions": rep.Summary.Assumptions, "pricing_version": rep.PricingVersion}

	// Root causes and unusual executions.
	clusters := analysis.Errors(actions)
	if len(clusters) > 5 {
		clusters = clusters[:5]
	}
	out["errors"] = clusters
	report := analysis.Anomalies(actions, 3.5)
	flagged := []analysis.SessionAnomaly{}
	for _, a := range report.Sessions {
		if len(a.Flags) > 0 || len(a.NovelTargets) > 0 {
			flagged = append(flagged, a)
		}
		if len(flagged) == 5 {
			break
		}
	}
	out["anomalies"] = map[string]any{"sessions": flagged, "enough_sessions_for_statistics": report.Sufficient}

	// Integrity: the log, signed heads and their public witnesses.
	v, err := st.Verify(ctx)
	if err != nil {
		return nil, err
	}
	heads, paths, err := checkpoint.Load(s.root)
	if err != nil {
		return nil, err
	}
	witnessed := 0
	for i := range heads {
		if receipt, found, err := witness.Load(paths[i]); err == nil && found && receipt.Check(heads[i]) == nil {
			witnessed++
		}
	}
	out["integrity"] = map[string]any{"events": v.Events, "pruned": v.Pruned, "tree_size": v.TreeSize, "root": v.Root,
		"intact": v.Break == "", "break": v.Break, "signed_heads": len(heads), "witnessed_heads": witnessed}
	return out, nil
}
