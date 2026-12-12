package bench

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

// WriteRST writes one table per scenario: a row per metric, a column per
// stack, in reStructuredText for the Sphinx documentation.
func WriteRST(w io.Writer, rows []Row, metas []map[string]any) {
	for _, m := range metas {
		fmt.Fprintf(w, ".. Run %v, %v, %v, %v CPUs, kernel %v, %v.\n", m["started"], m["mode"], m["cpu"], m["cpus"], m["kernel"], m["go"])
	}
	fmt.Fprintln(w)
	byScen := map[string][]Row{}
	var order []string
	for _, r := range rows {
		if _, ok := byScen[r.Scenario]; !ok {
			order = append(order, r.Scenario)
		}
		byScen[r.Scenario] = append(byScen[r.Scenario], r)
	}
	rank := map[string]int{}
	for i, s := range Scenarios {
		rank[s] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return rank[order[i]] < rank[order[j]] })
	for _, scen := range order {
		rs := byScen[scen]
		var stacks, metrics []string
		seenS, seenM := map[string]bool{}, map[string]bool{}
		cell := map[[2]string]string{}
		unit := map[string]string{}
		var notes []string
		for _, r := range rs {
			if !seenS[r.Stack] {
				seenS[r.Stack] = true
				stacks = append(stacks, r.Stack)
			}
			if !seenM[r.Metric] {
				seenM[r.Metric] = true
				metrics = append(metrics, r.Metric)
			}
			unit[r.Metric] = r.Unit
			cell[[2]string{r.Metric, r.Stack}] = format(r)
			if r.Metric == "error" || (r.Note != "" && math.IsNaN(r.Value)) {
				notes = append(notes, fmt.Sprintf("%s: %s", r.Stack, r.Note))
			}
		}
		fmt.Fprintf(w, ".. list-table:: %s\n   :header-rows: 1\n\n   * - Metric\n", scen)
		for _, s := range stacks {
			fmt.Fprintf(w, "     - %s\n", s)
		}
		for _, m := range metrics {
			label := m
			if u := unit[m]; u != "" && u != "bool" {
				label += " (" + u + ")"
			}
			fmt.Fprintf(w, "   * - %s\n", label)
			for _, s := range stacks {
				v := cell[[2]string{m, s}]
				if v == "" {
					v = "--"
				}
				fmt.Fprintf(w, "     - %s\n", v)
			}
		}
		fmt.Fprintln(w)
		for _, n := range notes {
			fmt.Fprintf(w, "- %s\n", strings.ReplaceAll(n, "\n", " "))
		}
		if len(notes) > 0 {
			fmt.Fprintln(w)
		}
	}
}

func format(r Row) string {
	if r.Metric == "error" {
		return "failed"
	}
	if math.IsNaN(r.Value) {
		return "none"
	}
	switch {
	case r.Unit == "bool":
		if r.Value != 0 {
			return "yes"
		}
		return "no"
	case math.Abs(r.Value) >= 100:
		return fmt.Sprintf("%.0f", r.Value)
	case math.Abs(r.Value) >= 10:
		return fmt.Sprintf("%.1f", r.Value)
	}
	return fmt.Sprintf("%.2f", r.Value)
}
