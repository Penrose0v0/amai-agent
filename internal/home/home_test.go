package home

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortablePathsSurviveAMove(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	h := Home{Root: filepath.Join(link, ".amai-agent")}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		filepath.Join(link, "code"):                     "~/code",
		filepath.Join(real, "code"):                     "~/code",
		filepath.Join(real, ".amai-agent", "workspace"): "@home/workspace",
		h.Root:               "@home",
		real:                 "~",
		"/opt/elsewhere":     "/opt/elsewhere",
		real + "-other/code": real + "-other/code",
	} {
		if got := h.Portable(in); got != want {
			t.Errorf("Portable(%q) = %q, want %q", in, got, want)
		}
	}
	t.Setenv("HOME", "/Users/next")
	next := Home{Root: "/data/agent"}
	for in, want := range map[string]string{
		"~/code": "/Users/next/code", "@home/workspace": "/data/agent/workspace", "/opt/x": "/opt/x", "~": "/Users/next", "@homework": "@homework",
	} {
		if got := next.Expand(in); got != want {
			t.Errorf("Expand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	h := Home{Root: t.TempDir()}
	if cfg, err := h.LoadConfig(); err != nil || cfg.DefaultBackend != "claude" {
		t.Fatalf("first use: %+v %v", cfg, err)
	}
	if cfg, err := h.LoadConfig(); err != nil || !cfg.Memory.AutoExtract {
		t.Fatalf("template does not load: %+v %v", cfg, err)
	}
	for body, want := range map[string]string{
		"defualt_backend = \"pi\"":       "unknown keys",
		"permissions = \"yolo\"":         "invalid permissions",
		"turn_timeout = \"-3s\"":         "must be positive",
		"[amai]\nenabled = true":         "exactly one",
		"[memory]\nrecall_limit = \"x\"": "recall_limit",
	} {
		if err := os.WriteFile(h.ConfigFile(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.LoadConfig(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
}
