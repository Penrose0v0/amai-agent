// Package backup copies the portable part of a data root to one archive and
// restores it on the same or another machine. Vendor sessions, installed
// runtimes and caches are never included, and logins only on request and only
// in an encrypted archive.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"filippo.io/age"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/acpx"
	"amai-agent/internal/execution/state/store"
)

const (
	formatVersion = 1
	manifestName  = "manifest.json"
	databaseName  = "state/agent.db"
	maxManifest   = 64 << 20
)

// roots are the archived parts of the data root besides the database.
var roots = []string{"config.toml", "memory", "skills", "workspace", "files"}

// Manifest is the first file of an archive.
type Manifest struct {
	Format    int       `json:"format"`
	Version   string    `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	Platform  string    `json:"platform"`
	Files     []File    `json:"files"`
	Skipped   []string  `json:"skipped,omitempty"` // symlinks and special files
}

// Login is a backend's login in an archive.
type Login struct {
	Backend string
	Moved   bool // it does not work where it came from any more
}

// Logins returns the logins in the archive.
func (m Manifest) Logins() []Login {
	var out []Login
	for _, f := range m.Files {
		switch f.Path {
		case acpx.ClaudeToken:
			out = append(out, Login{Backend: "claude"})
		case acpx.CodexLogin:
			out = append(out, Login{Backend: "codex", Moved: true})
		}
	}
	return out
}

// secrets are archived only when a passphrase is given. The API token and
// Amai's token are not among them: they belong to a machine.
var secrets = []string{acpx.ClaudeToken, acpx.CodexLogin}

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
	SHA256 string `json:"sha256"`
}

// Create writes an archive to target, which must not exist. The database is a
// consistent snapshot; other files are staged first so that the manifest
// describes exactly the archived bytes even while the agent is running.
//
// With a passphrase the archive is encrypted and includes the logins. The Codex
// login is moved, not copied: two machines refreshing it would lock each other
// out. It is removed here once the finished archive has been read back.
func Create(ctx context.Context, h home.Home, st *store.Store, version, target, passphrase string) (m Manifest, err error) {
	m = Manifest{Format: formatVersion, Version: version, CreatedAt: time.Now().UTC().Truncate(time.Second), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	target, err = filepath.Abs(target)
	if err != nil {
		return m, err
	}
	if _, err := os.Lstat(target); err == nil {
		return m, fmt.Errorf("%s already exists", target)
	}
	stage, err := os.MkdirTemp(h.CacheDir(), "backup-*")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)

	if err := os.MkdirAll(filepath.Join(stage, "state"), 0o700); err != nil {
		return m, err
	}
	if err := st.Snapshot(ctx, filepath.Join(stage, databaseName)); err != nil {
		return m, fmt.Errorf("snapshot database: %w", err)
	}
	if err := checkDatabase(filepath.Join(stage, databaseName)); err != nil {
		return m, err
	}
	for _, root := range roots {
		err := filepath.WalkDir(filepath.Join(h.Root, root), func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, err := filepath.Rel(h.Root, p)
			if err != nil {
				return err
			}
			switch {
			case d.IsDir():
				return os.MkdirAll(filepath.Join(stage, rel), 0o700)
			case !d.Type().IsRegular():
				m.Skipped = append(m.Skipped, filepath.ToSlash(rel))
				return nil
			}
			return copyFile(p, filepath.Join(stage, rel))
		})
		if err != nil {
			return m, err
		}
	}
	if passphrase != "" {
		for _, name := range secrets {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(stage, name)), 0o700); err != nil {
				return m, err
			}
			if err := copyFile(filepath.Join(h.Root, name), filepath.Join(stage, name)); err != nil {
				return m, err
			}
		}
	}
	err = filepath.WalkDir(stage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(stage, p)
		if err != nil {
			return err
		}
		f, err := describe(p)
		f.Path = filepath.ToSlash(rel)
		m.Files = append(m.Files, f)
		return err
	})
	if err != nil {
		return m, err
	}

	// Written next to the target, then renamed: a partial archive never has the final name.
	out, err := os.CreateTemp(filepath.Dir(target), ".amai-backup-*")
	if err != nil {
		return m, err
	}
	defer os.Remove(out.Name())
	if passphrase == "" {
		err = write(out, stage, m)
	} else {
		err = encrypt(out, passphrase, func(w io.Writer) error { return write(w, stage, m) })
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return m, err
	}
	if err := os.Rename(out.Name(), target); err != nil || passphrase == "" {
		return m, err
	}
	if _, err := Verify(ctx, target, passphrase); err != nil {
		os.Remove(target)
		return m, err
	}
	login := filepath.Join(h.Root, acpx.CodexLogin)
	if now, err := describe(login); err == nil && !slices.ContainsFunc(m.Files, func(f File) bool { return f.SHA256 == now.SHA256 }) {
		os.Remove(target)
		return m, errors.New("Codex refreshed its login meanwhile; try again when it is idle")
	}
	if err := os.Remove(login); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return m, err
	}
	return m, nil
}

func encrypt(out io.Writer, passphrase string, write func(io.Writer) error) error {
	to, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return err
	}
	w, err := age.Encrypt(out, to)
	if err != nil {
		return err
	}
	return errors.Join(write(w), w.Close())
}

const ageHeader = "age-encryption.org/v1"

// Encrypted reports whether reading an archive takes a passphrase.
func Encrypted(archive string) (bool, error) {
	in, err := os.Open(archive)
	if err != nil {
		return false, err
	}
	defer in.Close()
	head := make([]byte, len(ageHeader))
	_, err = io.ReadFull(in, head)
	return string(head) == ageHeader, ignoreShort(err)
}

func ignoreShort(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil // reported when it is read as an archive
	}
	return err
}

func write(w io.Writer, stage string, m Manifest) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	head, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: manifestName, Mode: 0o600, Size: int64(len(head)), ModTime: m.CreatedAt}); err != nil {
		return err
	}
	if _, err := tw.Write(head); err != nil {
		return err
	}
	for _, f := range m.Files {
		if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: int64(f.Mode), Size: f.Size, ModTime: m.CreatedAt}); err != nil {
			return err
		}
		in, err := os.Open(filepath.Join(stage, f.Path))
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		if err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // removed since it was listed
	}
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Chmod(info.Mode().Perm()|0o400), out.Close())
}

func describe(p string) (File, error) {
	in, err := os.Open(p)
	if err != nil {
		return File{}, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return File{}, err
	}
	sum := sha256.New()
	n, err := io.Copy(sum, in)
	return File{Size: n, Mode: uint32(info.Mode().Perm()), SHA256: hex.EncodeToString(sum.Sum(nil))}, err
}

func checkDatabase(p string) error {
	db, err := sql.Open("sqlite", p)
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("check database: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("database is damaged: %s", result)
	}
	return nil
}

// Verify checks an archive completely without extracting it anywhere permanent.
func Verify(ctx context.Context, archive, passphrase string) (Manifest, error) {
	dir, err := os.MkdirTemp("", "amai-verify-*")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(dir)
	return extract(ctx, archive, passphrase, dir)
}

// Restore unpacks an archive into a data root that does not exist yet or is
// empty. Nothing appears there until the whole archive has been verified.
// Scheduled jobs come back paused, because the machine the archive came from
// may still be running them.
func Restore(ctx context.Context, archive, passphrase string, h home.Home) (m Manifest, paused int64, err error) {
	if entries, err := os.ReadDir(h.Root); err == nil && len(entries) > 0 {
		return m, 0, fmt.Errorf("%s is not empty; restore into a new data root, or move the old one away first", h.Root)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return m, 0, err
	}
	parent := filepath.Dir(h.Root)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return m, 0, err
	}
	stage, err := os.MkdirTemp(parent, ".amai-restore-*")
	if err != nil {
		return m, 0, err
	}
	defer os.RemoveAll(stage)
	if m, err = extract(ctx, archive, passphrase, stage); err != nil {
		return m, 0, err
	}
	staged := home.Home{Root: stage}
	if err := staged.Init(); err != nil {
		return m, 0, err
	}
	st, err := store.Open(staged.StateDB()) // also migrates an older schema
	if err != nil {
		return m, 0, err
	}
	paused, err = st.PauseAllJobs(ctx)
	if err = errors.Join(err, st.Close()); err != nil {
		return m, 0, err
	}
	if err := os.Remove(h.Root); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return m, 0, err
	}
	return m, paused, os.Rename(stage, h.Root)
}

// extract unpacks into dir and checks every byte against the manifest.
func extract(ctx context.Context, archive, passphrase, dir string) (Manifest, error) {
	var m Manifest
	in, err := os.Open(archive)
	if err != nil {
		return m, err
	}
	defer in.Close()
	encrypted, err := Encrypted(archive)
	if err != nil {
		return m, err
	}
	var plain io.Reader = in
	if encrypted {
		from, err := age.NewScryptIdentity(passphrase)
		if err != nil {
			return m, err
		}
		if plain, err = age.Decrypt(in, from); err != nil {
			return m, fmt.Errorf("wrong passphrase or damaged archive: %w", err)
		}
	}
	gz, err := gzip.NewReader(plain)
	if err != nil {
		return m, fmt.Errorf("not a backup archive: %w", err)
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != manifestName || hdr.Size > maxManifest {
		return m, errors.New("not a backup archive: no manifest")
	}
	if err := json.NewDecoder(io.LimitReader(tr, hdr.Size)).Decode(&m); err != nil {
		return m, fmt.Errorf("read manifest: %w", err)
	}
	if m.Format != formatVersion {
		return m, fmt.Errorf("unsupported backup format %d", m.Format)
	}
	expected := map[string]File{}
	for _, f := range m.Files {
		if !allowed(f.Path) && !(encrypted && slices.Contains(secrets, f.Path)) {
			return m, fmt.Errorf("unexpected path %q in archive", f.Path)
		}
		expected[f.Path] = f
	}
	if _, ok := expected[databaseName]; !ok {
		return m, errors.New("archive has no database")
	}
	root, err := os.OpenRoot(dir) // no write can leave dir
	if err != nil {
		return m, err
	}
	defer root.Close()
	for {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, fmt.Errorf("read archive: %w", err)
		}
		want, ok := expected[hdr.Name]
		if !ok || hdr.Typeflag != tar.TypeReg {
			return m, fmt.Errorf("unexpected entry %q in archive", hdr.Name)
		}
		delete(expected, hdr.Name)
		if err := unpack(root, want, tr); err != nil {
			return m, fmt.Errorf("%s: %w", hdr.Name, err)
		}
	}
	if len(expected) > 0 {
		return m, fmt.Errorf("archive is incomplete: %d files are missing", len(expected))
	}
	return m, checkDatabase(filepath.Join(dir, databaseName))
}

func unpack(root *os.Root, want File, in io.Reader) error {
	if err := root.MkdirAll(path.Dir(want.Path), 0o700); err != nil {
		return err
	}
	out, err := root.OpenFile(want.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(want.Mode).Perm()|0o600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(in, want.Size+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if n != want.Size || hex.EncodeToString(sum.Sum(nil)) != want.SHA256 {
		return errors.New("content does not match the manifest")
	}
	return nil
}

func allowed(p string) bool {
	if p != path.Clean(p) || !filepath.IsLocal(p) || strings.Contains(p, `\`) {
		return false
	}
	first, _, _ := strings.Cut(p, "/")
	return p == databaseName || slices.Contains(roots, first)
}
