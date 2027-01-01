package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/acpx"
	"amai-agent/internal/execution/state/store"
)

func source(t *testing.T) (home.Home, *store.Store, string) {
	t.Helper()
	h := home.Home{Root: filepath.Join(t.TempDir(), "data")}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(h.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateSession(t.Context(), store.Session{ID: "s1", Title: "kept", Workspace: "@home/workspace", Backend: "a", Permissions: home.DenyAll, Origin: "chat"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(t.Context(), store.Job{ID: "j", Name: "j", Timezone: "UTC", Enabled: true, NextRun: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{
		"memory/global/a.md":  "a fact",
		"skills/x/run.sh":     "#!/bin/sh",
		"workspace/notes.txt": "notes",
		"files/s/f/photo.png": "a picture",
		"credentials/token":   "SECRET",
		"backends/acpx/x":     "SECRET",
		"cache/x":             "junk",
	} {
		full := filepath.Join(h.Root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(h.Root, "workspace", "link")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	m, err := Create(t.Context(), h, st, "test", archive, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Skipped) != 1 || m.Skipped[0] != "workspace/link" {
		t.Errorf("skipped %v", m.Skipped)
	}
	return h, st, archive
}

func TestRoundTrip(t *testing.T) {
	h, st, archive := source(t)
	if _, err := Create(t.Context(), h, st, "test", archive, ""); err == nil {
		t.Error("an existing file was overwritten")
	}
	if _, _, err := Restore(t.Context(), archive, "", h); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("restored over live data: %v", err)
	}
	next := home.Home{Root: filepath.Join(t.TempDir(), "new", "data")}
	_, paused, err := Restore(t.Context(), archive, "", next)
	if err != nil || paused != 1 {
		t.Fatalf("paused %d, %v", paused, err)
	}
	st2, err := store.Open(next.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if s, err := st2.Session(t.Context(), "s1"); err != nil || s.Title != "kept" {
		t.Errorf("%+v %v", s, err)
	}
	if data, err := os.ReadFile(filepath.Join(next.Root, "memory/global/a.md")); err != nil || string(data) != "a fact" {
		t.Errorf("%q %v", data, err)
	}
	if info, err := os.Stat(filepath.Join(next.Root, "skills/x/run.sh")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("executable bit lost: %v", err)
	}
	for _, path := range []string{"credentials/token", "backends/acpx", "cache/x"} {
		if _, err := os.Stat(filepath.Join(next.Root, path)); !os.IsNotExist(err) {
			t.Errorf("%s was included in the backup", path)
		}
	}
}

// rewrite copies an archive, letting edit change or drop each entry.
func rewrite(t *testing.T, archive string, edit func(h *tar.Header, data []byte) ([]byte, bool)) string {
	t.Helper()
	in, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	tw := tar.NewWriter(zw)
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		data, keep := edit(h, data)
		if !keep {
			continue
		}
		h.Size = int64(len(data))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	zw.Close()
	path := filepath.Join(t.TempDir(), "edited.tar.gz")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDamagedAndHostileArchivesAreRejected(t *testing.T) {
	_, _, archive := source(t)
	const victim = "memory/global/a.md"
	rename := func(to string) func(*tar.Header, []byte) ([]byte, bool) {
		return func(h *tar.Header, data []byte) ([]byte, bool) {
			if h.Name == manifestName {
				var m Manifest
				if err := json.Unmarshal(data, &m); err != nil {
					t.Fatal(err)
				}
				for i := range m.Files {
					if m.Files[i].Path == victim {
						m.Files[i].Path = to
					}
				}
				data, _ = json.Marshal(m)
			}
			if h.Name == victim {
				h.Name = to
			}
			return data, true
		}
	}
	cases := map[string]func(*tar.Header, []byte) ([]byte, bool){
		"changed content": func(h *tar.Header, d []byte) ([]byte, bool) {
			if h.Name == victim {
				d = []byte("b fact")
			}
			return d, true
		},
		"missing file":   func(h *tar.Header, d []byte) ([]byte, bool) { return d, h.Name != victim },
		"no manifest":    func(h *tar.Header, d []byte) ([]byte, bool) { return d, h.Name != manifestName },
		"path traversal": rename("memory/../../escaped"),
		"absolute path":  rename("/tmp/escaped"),
		"credentials":    rename("credentials/api-token"),
		"a plain login":  rename(acpx.ClaudeToken),
	}
	for name, edit := range cases {
		target := home.Home{Root: filepath.Join(t.TempDir(), "data")}
		if _, _, err := Restore(t.Context(), rewrite(t, archive, edit), "", target); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if left, _ := os.ReadDir(filepath.Dir(target.Root)); len(left) != 0 {
			t.Errorf("%s: left %v behind", name, left)
		}
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(t.TempDir(), "cut.tar.gz")
	if err := os.WriteFile(cut, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(t.Context(), cut, ""); err == nil {
		t.Error("truncated archive accepted")
	}
}

func TestLoginsMoveOnlyEncrypted(t *testing.T) {
	h, st, plain := source(t)
	logins := map[string]string{acpx.ClaudeToken: "claude-secret", acpx.CodexLogin: "codex-secret"}
	if err := os.MkdirAll(filepath.Join(h.BackendsDir(), "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range logins {
		if err := home.WriteFile(filepath.Join(h.Root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(plain)
	if m, err := Create(t.Context(), h, st, "test", plain, ""); err != nil || len(m.Logins()) != 0 {
		t.Fatalf("a plain archive has %v, %v", m.Logins(), err)
	}
	const pass = "correct horse battery"
	archive := filepath.Join(t.TempDir(), "b.age")
	m, err := Create(t.Context(), h, st, "test", archive, pass)
	if err != nil || len(m.Logins()) != 2 {
		t.Fatalf("%v, %v", m.Logins(), err)
	}
	if yes, err := Encrypted(archive); !yes || err != nil {
		t.Fatal("not encrypted", err)
	}
	if left, _ := os.ReadDir(h.CacheDir()); len(left) != 1 { // the file x of source
		t.Errorf("left %v behind", left)
	}
	// Codex's login exists once, Claude's token may be in both places.
	if _, err := os.Stat(filepath.Join(h.Root, acpx.CodexLogin)); !os.IsNotExist(err) {
		t.Error("the login of codex is still here")
	}
	if _, err := os.Stat(filepath.Join(h.Root, acpx.ClaudeToken)); err != nil {
		t.Error(err)
	}
	for _, wrong := range []string{"", "something else"} {
		if _, err := Verify(t.Context(), archive, wrong); err == nil {
			t.Errorf("opened with %q", wrong)
		}
	}
	next := home.Home{Root: filepath.Join(t.TempDir(), "data")}
	if _, _, err := Restore(t.Context(), archive, pass, next); err != nil {
		t.Fatal(err)
	}
	for name, text := range logins {
		path := filepath.Join(next.Root, name)
		data, _ := os.ReadFile(path)
		info, err := os.Stat(path)
		if err != nil || string(data) != text || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}
	if _, err := os.Stat(filepath.Join(next.Root, "credentials/token")); !os.IsNotExist(err) {
		t.Error("another credential was included")
	}
}
