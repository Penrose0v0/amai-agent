package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"amai-agent/internal/app/home"
)

func open(t *testing.T) (*Memory, home.Home) {
	t.Helper()
	h := home.Home{Root: t.TempDir()}
	m, err := Open(h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m, h
}

func add(t *testing.T, m *Memory, scope, kind, text string) Entry {
	t.Helper()
	e, created, err := m.Add(Entry{Scope: scope, Kind: kind, Source: SourceUser, Text: text})
	if err != nil || !created {
		t.Fatalf("Add(%q) = created %v, %v", text, created, err)
	}
	return e
}

func TestTokens(t *testing.T) {
	for in, want := range map[string]string{
		"部署流程":                    "部署 署流 流程",
		"我的部署":                    "部署",
		"Use Go 1.27 and SQLite!": "go 1 27 sqlite",
		"猫":                       "猫",
		"用Go写CLI":                 "用 go 写 cli",
		"データを保存する":                "デー ータ 保存",
	} {
		if got := strings.Join(Tokens(in), " "); got != want {
			t.Errorf("Tokens(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRecallRanksRelevantEntries(t *testing.T) {
	m, _ := open(t)
	add(t, m, Global, "preference", "用户喜欢简洁的中文回答")
	deploy := add(t, m, "shop", "project", "部署流程：先跑迁移，再重启 api 服务")
	add(t, m, "shop", "fact", "数据库使用 PostgreSQL 17")
	add(t, m, "other", "project", "部署流程使用 Kubernetes")
	coffee := add(t, m, Global, "fact", "The office coffee machine needs descaling every month")

	cases := []struct {
		query string
		want  string // "" means nothing relevant
	}{
		{"部署", deploy.ID}, // two characters: missed by unicode61 and trigram
		{"帮我看看线上怎么部署，另外检查一下昨天的日志有没有报错，如果有的话整理成表格发给我", deploy.ID},
		{"coffee machine", coffee.ID},
		{"量子力学的历史", ""},
		{"的了吗", ""},
		{`"quotes" OR (syntax) NEAR*`, ""},
	}
	for _, c := range cases {
		hits, err := m.Search(t.Context(), c.query, 3, Global, "shop")
		if err != nil {
			t.Fatalf("%q: %v", c.query, err)
		}
		switch {
		case c.want == "" && len(hits) > 0:
			t.Errorf("%q: unexpected hit %q (%.2f)", c.query, hits[0].Text, hits[0].Score)
		case c.want != "" && (len(hits) == 0 || hits[0].ID != c.want):
			t.Errorf("%q: got %+v", c.query, hits)
		}
		for _, h := range hits {
			if h.Scope == "other" {
				t.Errorf("%q leaked another project's memory", c.query)
			}
		}
	}
}

func TestManualEditsAndIndexLoss(t *testing.T) {
	m, h := open(t)
	e := add(t, m, Global, "fact", "The staging server is called heron")
	search := func(m *Memory, q string) int {
		t.Helper()
		hits, err := m.Search(t.Context(), q, 5)
		if err != nil {
			t.Fatal(err)
		}
		return len(hits)
	}
	if search(m, "heron") != 1 {
		t.Fatal("entry not found")
	}
	path := filepath.Join(h.MemoryDir(), Global, e.ID+".md")
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "heron", "pelican", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.MemoryDir(), Global, "note.md"), []byte("Backups run at midnight"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.MemoryDir(), Global, "broken.md"), []byte("---\nkind: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if search(m, "heron") != 0 || search(m, "pelican") != 1 || search(m, "midnight backups") != 1 {
		t.Fatal("index did not follow manual edits")
	}
	m.Close()
	if err := os.RemoveAll(h.CacheDir()); err != nil {
		t.Fatal(err)
	}
	m2, err := Open(h)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if search(m2, "pelican") != 1 {
		t.Fatal("index was not rebuilt from Markdown")
	}
}

func TestAddRejectsDuplicatesSecretsAndBadInput(t *testing.T) {
	m, _ := open(t)
	first := add(t, m, Global, "preference", "Always answer in Chinese.")
	dup, created, err := m.Add(Entry{Scope: "shop", Kind: "preference", Text: "always answer in chinese"})
	if err != nil || created || dup.ID != first.ID {
		t.Fatalf("duplicate: %+v %v %v", dup, created, err)
	}
	if _, _, err := m.Add(Entry{Text: "key is sk-" + strings.Repeat("a1", 16)}); !errors.Is(err, ErrSecret) {
		t.Fatalf("secret: %v", err)
	}
	for _, e := range []Entry{{Text: " "}, {Text: "x", Kind: "nope"}, {Text: "x", Scope: "../up"}, {Text: strings.Repeat("长", MaxText+1)}} {
		if _, _, err := m.Add(e); err == nil {
			t.Errorf("accepted %+v", e)
		}
	}
	if _, err := m.Get("../../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Errorf("path traversal: %v", err)
	}
}

func TestUpdateAndRemove(t *testing.T) {
	m, _ := open(t)
	e := add(t, m, "shop", "fact", "Port is 8080")
	text, pin := "Port is 9090", true
	got, err := m.Update(e.ID, &text, &pin)
	if err != nil || got.Text != text || !got.Pinned || !got.Created.Equal(e.Created) || got.Hash() == e.Hash() {
		t.Fatalf("Update = %+v, %v", got, err)
	}
	if _, err := m.Remove(e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(e.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after Remove: %v", err)
	}
}

func TestConcurrentWriters(t *testing.T) {
	m, h := open(t)
	other, err := Open(h) // stands in for a second process
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			target := []*Memory{m, other}[i%2]
			if _, _, err := target.Add(Entry{Text: fmt.Sprintf("unique%d fact%d number%d", i, i, i)}); err != nil {
				t.Error(err)
			}
			if _, err := target.Search(t.Context(), "fact3", 5); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	all, err := m.List()
	if err != nil || len(all) != 20 {
		t.Fatalf("got %d entries, %v", len(all), err)
	}
}

func TestAddKeepsSmallChanges(t *testing.T) {
	m, _ := open(t)
	add(t, m, Global, "fact", "The weekly report is sent to Prof. Tanaka and the whole team by mail every Friday before 17:00")
	add(t, m, Global, "fact", "The weekly report is sent to Prof. Tanaka and the whole team by mail every Friday before 18:00")
	add(t, m, Global, "preference", "Use tabs, not spaces")
	add(t, m, Global, "preference", "Use spaces, not tabs")
	add(t, m, Global, "preference", "提交之前要运行完整的测试")
	add(t, m, Global, "preference", "提交之前不要运行完整的测试")
}
