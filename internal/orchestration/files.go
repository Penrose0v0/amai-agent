package orchestration

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
)

// maxFiles bounds how many files go with one prompt.
const maxFiles = 20

var (
	// ErrNoFile means that a file is not there, or may not be shown.
	ErrNoFile = errors.New("there is no such file")
	// ErrFiles means that a prompt has more files than one can have.
	ErrFiles = fmt.Errorf("a message can have at most %d files", maxFiles)
)

// AddFile keeps something the user wants to send along in a session. It goes
// with the prompt that names it, and away with the session.
func (a *Agent) AddFile(ctx context.Context, sessionID, name string, content io.Reader) (store.File, error) {
	s, err := a.Store.Session(ctx, sessionID)
	if err != nil {
		return store.File{}, err
	}
	id, name := strings.ToLower(rand.Text()), fileName(name)
	dir := filepath.Join(a.Home.FilesDir(s.ID), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return store.File{}, err
	}
	err = func() error {
		out, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, content)
		return errors.Join(err, out.Close())
	}()
	if err != nil {
		return store.File{}, errors.Join(err, os.RemoveAll(dir))
	}
	return describe(dir, id, name)
}

// File finds a file of a session and where it is.
func (a *Agent) File(ctx context.Context, sessionID, id string) (store.File, string, error) {
	dir := filepath.Join(a.Home.FilesDir(sessionID), id)
	if id == "" || filepath.Base(id) != id || id == ".." {
		return store.File{}, "", ErrNoFile
	}
	// The agent may have put others next to one that was sent.
	messages, err := a.Store.Messages(ctx, sessionID, 0)
	if err != nil {
		return store.File{}, "", err
	}
	for _, m := range messages {
		for _, f := range m.Files {
			if path := filepath.Join(dir, f.Name); f.ID == id && regular(path) {
				return f, path, nil
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		return store.File{}, "", ErrNoFile
	}
	f, err := describe(dir, id, entries[0].Name())
	return f, filepath.Join(dir, f.Name), err
}

func (a *Agent) files(ctx context.Context, sessionID string, ids []string) ([]store.File, error) {
	if len(ids) > maxFiles {
		return nil, ErrFiles
	}
	var out []store.File
	for _, id := range ids {
		f, _, err := a.File(ctx, sessionID, id)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// list names files for a backend, with where they are.
func (a *Agent) list(sessionID string, files []store.File) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "- %s (%s, %d bytes)\n", filepath.Join(a.Home.FilesDir(sessionID), f.ID, f.Name), f.Type, f.Size)
	}
	return b.String()
}

// pictures are the files that a model can look at. It has to open the others.
func (a *Agent) pictures(sessionID string, files []store.File) []execution.Image {
	var out []execution.Image
	for _, f := range files {
		if image, ok := picture(filepath.Join(a.Home.FilesDir(sessionID), f.ID, f.Name)); ok {
			out = append(out, image)
		}
	}
	return out
}

// Picture finds a picture that an answer in a session shows by its path: one in
// the workspace, a file of the session, or a temporary file. Elsewhere the
// system may ask the user for permission, which would keep the answer waiting.
func (a *Agent) Picture(s store.Session, path string) (file, kind string, err error) {
	workspace := a.Home.Expand(s.Workspace)
	path = strings.TrimPrefix(path, "file://")
	if user, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, "~/") {
		path = filepath.Join(user, path[2:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	inside := func(path string) bool {
		return slices.ContainsFunc([]string{workspace, a.Home.FilesDir(s.ID), os.TempDir(), "/tmp"}, func(dir string) bool {
			real, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return false
			}
			for _, dir := range []string{dir, real} {
				if rel, err := filepath.Rel(dir, path); err == nil && filepath.IsLocal(rel) {
					return true
				}
			}
			return false
		})
	}
	if !inside(filepath.Clean(path)) { // before anything is looked up there
		return "", "", ErrNoFile
	}
	if path, err = filepath.EvalSymlinks(path); err != nil || !inside(path) || !regular(path) {
		return "", "", ErrNoFile
	}
	f, err := describe(filepath.Dir(path), "", filepath.Base(path))
	if err != nil || !strings.HasPrefix(f.Type, "image/") {
		return "", "", ErrNoFile
	}
	return path, f.Type, nil
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func describe(dir, id, name string) (store.File, error) {
	in, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return store.File{}, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return store.File{}, err
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(in, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return store.File{}, err
	}
	kind := http.DetectContentType(head[:n])
	if general := []string{"text/", "application/octet-stream", "application/zip"}; slices.ContainsFunc(general, func(p string) bool { return strings.HasPrefix(kind, p) }) {
		kind = cmp.Or(mime.TypeByExtension(filepath.Ext(name)), kind)
	}
	kind, _, _ = strings.Cut(kind, ";")
	return store.File{ID: id, Name: name, Type: kind, Size: info.Size()}, nil
}

// fileName makes a name from elsewhere safe to use and to show here.
func fileName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' ' // macOS has other kinds of space in the names of screenshots
		case strings.ContainsRune(`/\:`, r) || !unicode.IsPrint(r):
			return '_'
		}
		return r
	}, name))
	if ext := filepath.Ext(name); len(name) > 200 { // bytes: what file systems allow, with some room
		if len(ext) > 20 {
			ext = ""
		}
		name = strings.ToValidUTF8(name[:200-len(ext)], "") + ext
	}
	if strings.Trim(name, ".") == "" {
		return "file"
	}
	return name
}
