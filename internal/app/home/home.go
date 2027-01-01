// Package home owns the data root: where every kind of state lives, which of it
// is portable, and how absolute paths are stored so they survive a move.
package home

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EnvVar overrides the data root.
const EnvVar = "AMAI_AGENT_HOME"

// Home is a resolved data root.
type Home struct{ Root string }

// Resolve picks the data root: explicit flag, then environment, then ~/.amai-agent.
func Resolve(flag string) (Home, error) {
	root := flag
	if root == "" {
		root = os.Getenv(EnvVar)
	}
	if root == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return Home{}, err
		}
		root = filepath.Join(user, ".amai-agent")
	}
	if strings.HasPrefix(root, "~/") {
		user, err := os.UserHomeDir()
		if err != nil {
			return Home{}, err
		}
		root = filepath.Join(user, root[2:])
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Home{}, err
	}
	return Home{Root: abs}, nil
}

// Portable state: copied by backups.
func (h Home) ConfigFile() string { return filepath.Join(h.Root, "config.toml") }
func (h Home) MemoryDir() string  { return filepath.Join(h.Root, "memory") }
func (h Home) StateDB() string    { return filepath.Join(h.Root, "state", "agent.db") }
func (h Home) Workspace() string  { return filepath.Join(h.Root, "workspace") }
func (h Home) SkillsDir() string  { return filepath.Join(h.Root, "skills") }

// FilesDir holds what the user sent along in a session: <file id>/<name>.
func (h Home) FilesDir(session string) string { return filepath.Join(h.Root, "files", session) }

// Secret state: never copied by backups.
func (h Home) CredentialsDir() string { return filepath.Join(h.Root, "credentials") }

// Machine-local state: rebuilt on each machine, never copied.
func (h Home) BackendsDir() string { return filepath.Join(h.Root, "backends") }
func (h Home) RuntimeDir() string  { return filepath.Join(h.Root, "runtime") }
func (h Home) CacheDir() string    { return filepath.Join(h.Root, "cache") }
func (h Home) RunDir() string      { return filepath.Join(h.Root, "run") }

// Init creates the directory skeleton with private permissions.
func (h Home) Init() error {
	for _, dir := range []string{
		h.Root, h.MemoryDir(), filepath.Dir(h.StateDB()), h.Workspace(), h.SkillsDir(), h.FilesDir(""),
		h.CredentialsDir(), h.BackendsDir(), h.RuntimeDir(), h.CacheDir(), h.RunDir(),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

const homePrefix = "@home"

// Portable rewrites an absolute path so it can be resolved on another machine:
// paths in the data root become "@home/...", paths in the user's home "~/...".
// Either directory may be reached through a symlink.
func (h Home) Portable(path string) string {
	if rel, ok := within(h.Root, path); ok {
		return join(homePrefix, rel)
	}
	if user, err := os.UserHomeDir(); err == nil {
		if rel, ok := within(user, path); ok {
			return join("~", rel)
		}
	}
	return path
}

// Expand reverses Portable on the current machine.
func (h Home) Expand(path string) string {
	if path == homePrefix || strings.HasPrefix(path, homePrefix+"/") {
		return filepath.Join(h.Root, strings.TrimPrefix(path, homePrefix))
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		if user, err := os.UserHomeDir(); err == nil {
			return filepath.Join(user, path[1:])
		}
	}
	return path
}

func within(root, path string) (string, bool) {
	roots := []string{root}
	if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
		roots = append(roots, real)
	}
	for _, root := range roots {
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return rel, true
		}
	}
	return "", false
}

// Inside reports whether path is dir or below it, after following links.
func Inside(dir, path string) bool {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	_, ok := within(dir, path)
	return ok
}

// ProjectRoot is the Git repository around a directory, or the directory itself.
func ProjectRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if d == filepath.Dir(d) {
			return dir
		}
	}
}

// Trusted returns the trusted project that a directory belongs to, or "".
func (h Home) Trusted(cfg Config, dir string) string {
	for _, p := range cfg.TrustedProjects {
		if p = h.Expand(p); Inside(p, dir) {
			return p
		}
	}
	return ""
}

func join(prefix, rel string) string {
	if rel == "." {
		return prefix
	}
	return prefix + "/" + filepath.ToSlash(rel)
}

// CheckWorkspace resolves a workspace to an existing absolute directory.
func CheckWorkspace(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("workspace %s does not exist on this machine; run `amai-agent relocate <old-prefix> <new-prefix>` if it moved", abs)
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace %s is not a directory", abs)
	}
	return filepath.EvalSymlinks(abs)
}

// WriteFile atomically replaces path.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// NewID returns a sortable, readable identifier such as "20261226-1a2b3c4d".
func NewID() string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return time.Now().Format("20060102") + "-" + hex.EncodeToString(b[:])
}
