package cli

import (
	"fmt"
	"math/big"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/projectreport"
)

type executionSpend struct {
	id       string
	amount   *big.Rat
	coverage cost.Coverage
}

func projectReportOverview(r projectreport.Report) string {
	var b strings.Builder
	selection := "executions"
	if r.Scope.Mode == "selected_executions" {
		selection = "selected executions"
	}
	title := filepath.Base(r.ProjectRoot)
	if r.Scope.Name != "" {
		title += " / " + r.Scope.Name
	}
	fmt.Fprintf(&b, "%s — %d %s\n\n", terminalText(title, false), len(r.Scope.SessionIDs), selection)
	b.WriteString("Estimated model cost (Standard API): ")
	if len(r.Cost.Summary.Calculated) == 0 {
		b.WriteString("unavailable")
	}
	for i, amount := range r.Cost.Summary.Calculated {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s %s", terminalText(amount.Currency, false), overviewMoney(exactMoney(amount.Value)))
	}
	b.WriteByte('\n')
	c := r.Cost.Summary.Coverage
	fmt.Fprintf(&b, "Coverage: %d usage records valued; %d excluded or unpriced.", c.Priced+c.Partial, c.Unpriced+c.Conflicts)
	if c.RawOnly > 0 {
		fmt.Fprintf(&b, " %d raw-only events could not be interpreted.", c.RawOnly)
	}
	if c.Partial > 0 {
		b.WriteString(" Some charge categories remain incomplete.")
	}
	b.WriteByte('\n')
	for _, assumption := range r.Cost.Summary.Assumptions {
		if assumption.Issue == "served_model_unconfirmed" {
			b.WriteString("Valuation assumption: requested model used where the served model was not captured.\n")
			break
		}
	}
	if r.Outcomes == nil {
		b.WriteString("Cost per outcome: unavailable — no outcome source connected.\n")
	} else {
		fmt.Fprintf(&b, "Accepted (%s): %d\n", terminalText(r.Unit, false), r.Outcomes.Accepted)
		fmt.Fprintf(&b, "Average per accepted %s: ", terminalText(r.Unit, false))
		if len(r.Average) == 0 {
			switch r.AverageStatus {
			case "no_accepted_outcomes":
				b.WriteString("unavailable — no accepted outcomes")
			default:
				b.WriteString("unavailable — no priced usage")
			}
		} else {
			for i, v := range r.Average {
				if i > 0 {
					b.WriteString("; ")
				}
				fmt.Fprintf(&b, "%s %s", terminalText(v.Currency, false), v.Value)
			}
			b.WriteString(" (project-wide average, including unsuccessful work)")
		}
		b.WriteByte('\n')
		if r.Outcomes.DuplicateRows > 0 {
			fmt.Fprintf(&b, "Outcome inventory: %d distinct; %d duplicate rows ignored.\n", r.Outcomes.Total, r.Outcomes.DuplicateRows)
		}
		if r.Attribution != nil && len(r.Attribution.Issues) > 0 {
			b.WriteString("Outcome scope/attribution has gaps; inspect --details.\n")
		}
	}
	byCurrency := make(map[string][]executionSpend)
	withoutPrice := 0
	for _, g := range r.Cost.Groups {
		if len(g.Calculated) == 0 {
			withoutPrice++
		}
		for _, a := range g.Calculated {
			byCurrency[a.Currency] = append(byCurrency[a.Currency], executionSpend{id: g.SessionID, amount: exactMoney(a.Value), coverage: g.Coverage})
		}
	}
	// Summary currencies are already sorted and never converted or combined.
	for _, currency := range r.Cost.Summary.Calculated {
		rows := byCurrency[currency.Currency]
		sort.Slice(rows, func(i, j int) bool {
			cmp := rows[i].amount.Cmp(rows[j].amount)
			if cmp != 0 {
				return cmp > 0
			}
			return rows[i].id < rows[j].id
		})
		fmt.Fprintf(&b, "\nMost expensive executions (%s)\n", terminalText(currency.Currency, false))
		b.WriteString("  ESTIMATE    EXECUTION                             COVERAGE\n")
		for _, row := range rows[:min(5, len(rows))] {
			state := "known usage"
			if row.coverage.Partial > 0 || row.coverage.Unpriced > 0 || row.coverage.Conflicts > 0 {
				state = "partial"
			}
			fmt.Fprintf(&b, "  %10s  %-36s  %s\n", overviewMoney(row.amount), terminalText(row.id, false), state)
		}
		if len(rows) > 5 {
			fmt.Fprintf(&b, "  %d more executions; --details shows all.\n", len(rows)-5)
		}
	}
	if withoutPrice > 0 {
		fmt.Fprintf(&b, "\n%d executions have no priced usage.\n", withoutPrice)
	}
	b.WriteString("\nInspect work: mnemo summary EXECUTION_ID\nAccounting evidence: mnemo report --details\n")
	return b.String()
}

func exactMoney(value string) *big.Rat {
	v, ok := new(big.Rat).SetString(value)
	if !ok {
		panic("cli: invalid calculated money")
	}
	return v
}

// Keep small but nonzero amounts visible instead of rounding them to free.
func overviewMoney(value *big.Rat) string {
	if value.Sign() != 0 && value.Cmp(big.NewRat(1, 100)) < 0 {
		text := value.FloatString(6)
		if text == "0.000000" {
			return "<0.000001"
		}
		return text
	}
	return value.FloatString(2)
}
