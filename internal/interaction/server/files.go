package server

import (
	"errors"
	"net/http"
	"os"

	"amai-agent/internal/orchestration"
)

// maxFile bounds one file that is uploaded.
const maxFile = 100 << 20

var errTooLarge = errors.New("the file is too large")

// addFile keeps a file, which is the body, for a prompt that will name it.
func (s *api) addFile(w http.ResponseWriter, r *http.Request) {
	f, err := s.Agent.AddFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("name"), http.MaxBytesReader(w, r.Body, maxFile))
	if limit := (*http.MaxBytesError)(nil); errors.As(err, &limit) {
		err = errTooLarge
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusCreated, f)
}

func (s *api) file(w http.ResponseWriter, r *http.Request) {
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	f, path, err := s.Agent.File(r.Context(), v.ID, r.PathValue("file"))
	if err != nil {
		fail(w, err)
		return
	}
	serve(w, r, path, f.Type)
}

// picture is one that an answer shows by its path.
func (s *api) picture(w http.ResponseWriter, r *http.Request) {
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	path, kind, err := s.Agent.Picture(v, r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	serve(w, r, path, kind)
}

func serve(w http.ResponseWriter, r *http.Request, path, kind string) {
	in, err := os.Open(path)
	if err != nil {
		fail(w, orchestration.ErrNoFile)
		return
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", info.ModTime(), in)
}
