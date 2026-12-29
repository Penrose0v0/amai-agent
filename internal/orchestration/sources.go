package orchestration

import (
	"encoding/json"
	"slices"
	"strings"

	"amai-agent/internal/execution/state/store"
)

// maxSources bounds what is kept with an answer.
const maxSources = 12

// addSources notes where in the user's personal memory a tool's result comes
// from, so that the user can check the answer against it. It goes by what was
// read and not by what the answer claims.
func addSources(sources []store.Source, tool, result string) []store.Source {
	name, ok := strings.CutPrefix(tool, "mcp__amai__")
	var r struct {
		Results  []store.Source    `json:"results"`
		Category string            `json:"category"`
		Topic    string            `json:"topic"`
		Sections []json.RawMessage `json:"sections"`
		Date     string            `json:"date"`
		Exists   bool              `json:"exists"`
	}
	if !ok || json.Unmarshal([]byte(result), &r) != nil {
		return sources
	}
	var found []store.Source
	switch {
	case name == "search_memory":
		found = r.Results
	case name == "get_timeline" && r.Exists:
		found = []store.Source{{Category: "daily", Date: r.Date}}
	case name == "get_memory" && len(r.Sections) > 0:
		found = []store.Source{{Category: r.Category, Section: r.Topic}}
	}
	for _, s := range found {
		if len(sources) < maxSources && s.Category != "" && !slices.Contains(sources, s) {
			sources = append(sources, s)
		}
	}
	return sources
}
