// Command eval measures long-term memory: `go run ./eval retrieval` the search
// on its own, `go run ./eval agent` a real Claude Code that uses it. The
// measures are explained in docs/benchmark.md. It is not part of the product.
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Report is what a run leaves in eval/results.
type Report struct {
	Kind     string         `json:"kind"`
	Date     string         `json:"date"`
	Commit   string         `json:"commit"`
	Settings map[string]any `json:"settings"`
	Metrics  []Metric       `json:"metrics"`
	Cases    any            `json:"cases"`
}

// Metric keeps the counts, because most groups are small.
type Metric struct {
	Name  string  `json:"name"`
	Group string  `json:"group,omitempty"`
	Value float64 `json:"value"`
	Of    int     `json:"of,omitempty"` // number of cases behind a rate or a mean
}

func main() {
	if len(os.Args) != 2 {
		fail(fmt.Errorf("usage: go run ./eval retrieval|agent"))
	}
	var r *Report
	var err error
	switch os.Args[1] {
	case "retrieval":
		r, err = retrieval()
	case "agent":
		r, err = agent()
	default:
		err = fmt.Errorf("unknown evaluation %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
	r.Kind, r.Date = os.Args[1], time.Now().Format("2006-01-02T15:04:05Z07:00")
	commit, _ := exec.Command("git", "describe", "--always", "--dirty", "--exclude=*").Output()
	r.Commit = strings.TrimSpace(string(commit))
	for _, m := range r.Metrics {
		of := ""
		if m.Of > 0 {
			of = fmt.Sprintf("  (%d)", m.Of)
		}
		fmt.Printf("%-46s %-20s %8.2f%s\n", m.Name, m.Group, m.Value, of)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fail(err)
	}
	path := fmt.Sprintf("eval/results/%s-%s.json", time.Now().Format("2006-01-02-150405"), r.Kind)
	if err := os.MkdirAll("eval/results", 0o755); err != nil {
		fail(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		fail(err)
	}
	fmt.Println("\nwritten to", path)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// tally collects values under a metric and a group, in order of appearance.
type tally struct {
	keys   []Metric
	values map[Metric][]float64
}

func (t *tally) add(name, group string, v float64) {
	k := Metric{Name: name, Group: group}
	if t.values == nil {
		t.values = map[Metric][]float64{}
	}
	if _, ok := t.values[k]; !ok {
		t.keys = append(t.keys, k)
	}
	t.values[k] = append(t.values[k], v)
}

func (t *tally) yes(name, group string, ok bool) {
	if ok {
		t.add(name, group, 1)
	} else {
		t.add(name, group, 0)
	}
}

func (t *tally) means() []Metric {
	var out []Metric
	for _, k := range t.keys {
		sum := 0.0
		for _, v := range t.values[k] {
			sum += v
		}
		k2 := k
		k2.Of = len(t.values[k])
		k2.Value = round(sum / float64(k2.Of))
		out = append(out, k2)
	}
	return out
}

func round(v float64) float64 { return math.Round(v*1000) / 1000 }

func percentile(values []float64, p float64) float64 {
	v := slices.Sorted(slices.Values(values))
	return round(v[int(math.Ceil(p*float64(len(v))))-1])
}
