package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"kanbo/internal/store"
)

// Artifacts are HTML pages an agent registered for the human to look at (see store/artifacts.go). They come
// in through POST /api/artifacts, which `kanbo artifact add` calls, and are shown in the UI inside a
// sandboxed iframe.

// maxArtifactBody is how large a registration may be: the files arrive base64-encoded, and the page as a
// JSON string, which escaping makes longer.
const maxArtifactBody = 1<<20 + 2*store.MaxArtifactTotal

func (s *Server) artifactRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/artifacts", s.saveArtifact)
	mux.HandleFunc("GET /api/artifacts/{id}", s.getArtifact)
	mux.HandleFunc("DELETE /api/artifacts/{id}", s.deleteArtifact)
	mux.HandleFunc("GET /api/projects/{id}/artifacts", s.listArtifacts)
	mux.HandleFunc("GET /artifacts/{id}/{path...}", s.serveArtifact)
}

// saveArtifact registers a page in a project, or replaces the one of the same title there.
func (s *Server) saveArtifact(w http.ResponseWriter, r *http.Request) {
	var in struct {
		// Project is the project's name or id.
		Project string `json:"project"`
		Title   string `json:"title"`
		HTML    string `json:"html"`
		TaskID  string `json:"task_id"`
		// Repo is the repository of the project (its id or name) the page is about; empty = that of the task, or none.
		Repo string `json:"repo"`
		// Files go with the page (css, js, pictures): a relative path each, and the content in base64.
		Files []struct {
			Path string `json:"path"`
			Data string `json:"data"`
		} `json:"files"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Files) > store.MaxArtifactFiles {
		writeErr(w, fmt.Errorf("%w: 付随ファイルは%d個までです", store.ErrBadInput, store.MaxArtifactFiles))
		return
	}
	files := []store.ArtifactFile{}
	for _, f := range in.Files {
		// Checked before decoding, so that what is wrong with a path is said first.
		if err := store.CheckArtifactPath(f.Path); err != nil {
			writeErr(w, err)
			return
		}
		data, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			writeErr(w, fmt.Errorf("%w: 付随ファイル %s の data は base64 で渡してください", store.ErrBadInput, f.Path))
			return
		}
		files = append(files, store.ArtifactFile{Path: f.Path, Data: data})
	}
	a, created, err := s.Store.SaveRepoArtifact(r.Context(), in.Project, in.Repo, in.Title, in.TaskID, []byte(in.HTML), files)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"artifact": a, "created": created, "url": "http://" + r.Host + artifactPath(a.ID)})
}

// artifactPath is where an artifact's page is served.
func artifactPath(id string) string { return "/artifacts/" + id + "/" + store.ArtifactIndex }

func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.GetArtifact(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": a})
}

func (s *Server) deleteArtifact(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteArtifact(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// listArtifacts lists a project's artifacts, the most recently registered first. The project is named by
// its id or, for the command line, its name.
func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	projects, err := s.Store.ListProjects(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	id, found := r.PathValue("id"), false
	for _, p := range projects {
		if p.ID == id {
			found = true
		}
	}
	for _, p := range projects {
		if !found && strings.EqualFold(p.Name, id) {
			id, found = p.ID, true
		}
	}
	if !found {
		writeErr(w, store.ErrNotFound)
		return
	}
	as, err := s.Store.ListRepoArtifacts(r.Context(), id, repoFilter(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": as})
}

// serveArtifact serves an artifact's page, or one of the files that go with it.
func (s *Server) serveArtifact(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	if name == "" {
		name = store.ArtifactIndex
	}
	mime, ok := store.ArtifactType(name)
	if !ok {
		writeErr(w, store.ErrNotFound)
		return
	}
	data, updated, err := s.Store.ArtifactContent(r.Context(), r.PathValue("id"), name)
	if err != nil {
		writeErr(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mime)
	// Opaque origin: scripts in the page cannot reach Kanbo's API as Kanbo, whether framed or opened alone.
	h.Set("Content-Security-Policy", "sandbox allow-scripts allow-popups; default-src 'self' 'unsafe-inline' data: blob:")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.UnixMilli(updated), bytes.NewReader(data))
}
