package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/memory"
)

//go:embed retrieval.json
var retrievalData []byte

type note struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
	Days  int    `json:"days"` // since it was last changed
	Text  string `json:"text"`
}

type dataset struct {
	Memories []note `json:"memories"`
	Scope    string `json:"workspace_scope"`
	Queries  []struct {
		ID       string   `json:"id"`
		Type     string   `json:"type"`
		As       string   `json:"as"` // prompt: automatic recall; search: the memory_search tool
		Text     string   `json:"text"`
		Relevant []string `json:"relevant"`
		Outdated []string `json:"outdated"`
	} `json:"queries"`
	Writes []struct {
		Type string `json:"type"`
		Old  string `json:"old"`
		New  string `json:"new"`
	} `json:"writes"`
}

// The limits of the product: home.Defaults for prompts, mcpserver for searches.
var limits = map[string]int{"prompt": home.Defaults().Memory.RecallLimit, "search": 8}

type found struct {
	Query string   `json:"query"`
	Size  int      `json:"entries"`
	Hits  []string `json:"hits"`
	Miss  bool     `json:"miss,omitempty"`
}

func retrieval() (*Report, error) {
	var d dataset
	if err := json.Unmarshal(retrievalData, &d); err != nil {
		return nil, err
	}
	ctx := context.Background()
	var t tally
	var cases []any
	var speed []Metric
	for _, size := range []int{len(d.Memories), 1000, 10000} {
		dir, err := os.MkdirTemp("", "amai-eval-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		h := home.Home{Root: dir}
		if err := writeNotes(h, append(slices.Clone(d.Memories), filler(size-len(d.Memories))...)); err != nil {
			return nil, err
		}
		m, err := memory.Open(h)
		if err != nil {
			return nil, err
		}
		defer m.Close()
		group := fmt.Sprintf("%d entries", size)

		start := time.Now()
		if _, err := m.Search(ctx, "warm up", 1); err != nil {
			return nil, err
		}
		speed = append(speed, Metric{Name: "build index, ms", Group: group, Value: ms(start)})
		var took []float64
		for range 3 {
			for _, q := range d.Queries {
				start := time.Now()
				if _, err := m.Search(ctx, q.Text, limits[q.As], memory.Global, d.Scope); err != nil {
					return nil, err
				}
				took = append(took, ms(start))
			}
		}
		speed = append(speed, Metric{Name: "search p50, ms", Group: group, Value: percentile(took, 0.5), Of: len(took)},
			Metric{Name: "search p95, ms", Group: group, Value: percentile(took, 0.95), Of: len(took)})

		for _, q := range d.Queries {
			hits, err := m.Search(ctx, q.Text, limits[q.As], memory.Global, d.Scope)
			if err != nil {
				return nil, err
			}
			ids, chars := []string{}, 0
			for _, h := range hits {
				ids = append(ids, fmt.Sprintf("%s %.2f", h.ID, h.Score))
				chars += utf8.RuneCountInString(h.Text)
			}
			rank := func(id string) int { return slices.IndexFunc(hits, func(h memory.Hit) bool { return h.ID == id }) }
			c := found{Query: q.ID, Size: size, Hits: ids}
			suffix := ", " + group
			if len(q.Relevant) == 0 {
				t.yes("nothing returned"+suffix, q.Type, len(hits) == 0)
				t.add("irrelevant entries returned"+suffix, q.Type, float64(len(hits)))
			} else {
				at := rank(q.Relevant[0]) // every query of this set has one right answer
				c.Miss = at < 0
				for _, g := range []string{q.Type, "all"} {
					t.yes("found"+suffix, g, at >= 0)
					t.yes("found first"+suffix, g, at == 0)
				}
				if len(hits) > 0 {
					right := 0
					if at >= 0 {
						right = 1
					}
					t.add("share of right entries"+suffix, "all", float64(right)/float64(len(hits)))
				}
				if len(q.Outdated) > 0 {
					old := rank(q.Outdated[0])
					t.yes("new before outdated"+suffix, q.Type, at >= 0 && (old < 0 || at < old))
					t.yes("outdated also returned"+suffix, q.Type, old >= 0)
				}
			}
			t.add("characters returned"+suffix, "all", float64(chars))
			cases = append(cases, c)
		}
	}

	for _, w := range d.Writes {
		kept, err := addBoth(w.Old, w.New)
		if err != nil {
			return nil, err
		}
		switch w.Type {
		case "same":
			t.yes("repeat recognised", "writing", !kept)
		default:
			t.yes("change or new fact kept", "writing: "+w.Type, kept)
		}
		cases = append(cases, map[string]any{"write": w.New, "type": w.Type, "kept": kept})
	}
	return &Report{Settings: map[string]any{"limits": limits}, Metrics: append(t.means(), speed...), Cases: cases}, nil
}

func addBoth(old, new string) (kept bool, err error) {
	dir, err := os.MkdirTemp("", "amai-eval-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	m, err := memory.Open(home.Home{Root: dir})
	if err != nil {
		return false, err
	}
	defer m.Close()
	if _, _, err := m.Add(memory.Entry{Text: old}); err != nil {
		return false, err
	}
	_, kept, err = m.Add(memory.Entry{Text: new})
	return kept, err
}

func writeNotes(h home.Home, notes []note) error {
	for _, n := range notes {
		if n.Scope == "" {
			n.Scope = memory.Global
		}
		dir := filepath.Join(h.MemoryDir(), n.Scope)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		at := time.Now().AddDate(0, 0, -n.Days).Format(time.RFC3339)
		text := fmt.Sprintf("---\nkind: %s\nsource: user\ncreated: %s\nupdated: %s\n---\n\n%s\n", n.Kind, at, at, n.Text)
		if err := os.WriteFile(filepath.Join(dir, n.ID+".md"), []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// filler makes entries about other things, from everyday words that also occur
// in the queries. The seed is fixed, so every run sees the same ones.
func filler(n int) []note {
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(words string) string { w := strings.Split(words, "|"); return w[r.IntN(len(w))] }
	out := make([]note, 0, max(n, 0))
	for i := range n {
		var text string
		if r.IntN(3) > 0 {
			text = fmt.Sprintf("The %s %s of %s %s %s; %s",
				pick("new|old|shared|internal|public|nightly|weekly"), pick("build|service|table|server|test|report|dataset|script|page|schedule"),
				pick("atlas|cedar|comet|delta|ember|falcon|granite|indigo|juniper|kestrel"), pick("runs on|depends on|was moved to|is documented in|fails without|is reviewed by"),
				pick("the wiki|port 5432|a cron job|the platform team|Redis|the second region|a feature flag|Kubernetes"),
				pick("check it before a release|ask in the channel first|the limit is 200 per minute|this changed last spring|it takes about an hour|keep the old one for a month"))
		} else {
			text = fmt.Sprintf("%s的%s%s%s，%s",
				pick("北斗|青松|白鹭|远山|云雀|晨星|海棠"), pick("数据库|接口|文档|服务器|测试|报告|任务|页面"),
				pick("每周|每天|月底|发布前"), pick("需要更新|会自动备份|由值班同事检查|重新生成"),
				pick("失败时看日志|时间大约一小时|改动前先通知大家|旧版本保留一个月|结果发到群里"))
		}
		out = append(out, note{ID: fmt.Sprintf("x%05d", i), Kind: pick("project|experience|fact"), Days: 1 + r.IntN(400), Text: text})
	}
	return out
}

func ms(since time.Time) float64 { return round(float64(time.Since(since).Microseconds()) / 1000) }
