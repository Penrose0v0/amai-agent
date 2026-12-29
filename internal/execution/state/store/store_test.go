package store

import (
	"path/filepath"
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
		if err != nil || len(list) != 1 || list[0].Text != "hello" || list[0].Sources != nil {
			t.Fatalf("%+v %v", list, err)
		}
		s.Close()
	}
}
