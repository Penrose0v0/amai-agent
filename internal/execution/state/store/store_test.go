package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestMigration opens a database as version 1 left it.
func TestMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema + `
		PRAGMA user_version = 1;
		INSERT INTO sessions(id,workspace,backend,permissions,created_at,updated_at) VALUES('s','/w','claude','approve-reads',1,1);
		INSERT INTO messages VALUES('s',1,'assistant','claude','hello','complete',1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 { // and as we left it ourselves
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		list, err := s.Messages(t.Context(), "s", 0)
		if err != nil || len(list) != 1 || list[0].Text != "hello" || list[0].Sources != nil || list[0].Files != nil {
			t.Fatalf("%+v %v", list, err)
		}
		s.Close()
	}
}

func TestSearch(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, v := range []struct{ id, title, text string }{
		{"old", "Trip to Kyoto", "Where can I see 100% of the maples?"},
		{"new", "预算", strings.Repeat("前言。", 20) + "Atlas 的预算是多少？" + strings.Repeat("后记。", 60)},
		{"none", "", ""},
	} {
		if err := s.CreateSession(t.Context(), Session{ID: v.id, Title: v.title}); err != nil {
			t.Fatal(err)
		}
		if v.text == "" {
			continue
		}
		if _, err := s.Append(t.Context(), v.id, Message{Role: "user", Text: v.text, Status: Complete}); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"kyoto":       "old:",
		"ATLAS 预算":    "new:…" + strings.Repeat("前言。", 8) + "Atlas 的预算是多少？",
		"kyoto atlas": "",
		"100%":        "old:Where can I see 100% of the maples?",
		"0%o":         "",
		"_":           "",
		" ":           "",
		"a":           "new:|old:",
	} {
		list, err := s.Search(t.Context(), query, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range list {
			got = append(got, fmt.Sprintf("%s:%s", f.ID, f.Match))
		}
		if query == "a" {
			if len(got) != 2 || !strings.HasPrefix(got[0], "new:") {
				t.Errorf("%q: %q", query, got)
			}
		} else if all := strings.Join(got, "|"); want == "" && all != "" || !strings.HasPrefix(all, want) || len([]rune(all)) > 140 {
			t.Errorf("%q: %q, want %q", query, all, want)
		}
	}
}
