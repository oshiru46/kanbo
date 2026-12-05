package server

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"kanbo/internal/store"
)

// Artifacts are HTML files in a project's repository, shown in the UI inside a sandboxed iframe.
const maxArtifacts = 200

var artifactTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8",
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".json": "application/json; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg",
	".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".ico": "image/x-icon", ".woff2": "font/woff2",
	".woff": "font/woff", ".txt": "text/plain; charset=utf-8", ".csv": "text/csv; charset=utf-8",
}

var skipDirs = map[string]bool{"node_modules": true, ".git": true, "vendor": true, ".kanbo-scratch": true, "dist": true, "target": true}

func (s *Server) artifactRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects/{id}/artifacts", s.listArtifacts)
	mux.HandleFunc("GET /artifacts/{id}/{path...}", s.serveArtifact)
}

// artifactRoot is the project's repository folder, when Kanbo can read it directly (a local environment).
func (s *Server) artifactRoot(r *http.Request) (string, error) {
	p, err := s.Store.GetProject(r.Context(), r.PathValue("id"))
	if err != nil {
		return "", err
	}
	if p.Repo == "" {
		return "", fmt.Errorf("%w: このプロジェクトにはリポジトリがありません", store.ErrBadInput)
	}
	if p.EnvID != "" {
		env, err := s.Store.GetEnvironment(r.Context(), p.EnvID)
		if err != nil {
			return "", err
		}
		if env.Kind != store.EnvLocal {
			return "", fmt.Errorf("%w: ローカル環境のリポジトリだけ表示できます", store.ErrBadInput)
		}
	}
	root, err := filepath.EvalSymlinks(p.Repo)
	if err != nil {
		return "", fmt.Errorf("%w: リポジトリのフォルダを開けません", store.ErrBadInput)
	}
	return root, nil
}

// resolveArtifact maps a slash-separated relative path to a file inside root. Absolute paths, "..", and
// symlinks that lead outside root are refused; only the allowed extensions are served.
func resolveArtifact(root, rel string) (string, error) {
	bad := fmt.Errorf("%w: path", store.ErrNotFound)
	if rel == "" || strings.ContainsAny(rel, "\\\x00:") || strings.HasPrefix(rel, "/") {
		return "", bad
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || seg == "" || skipDirs[seg] {
			return "", bad
		}
	}
	if _, ok := artifactTypes[strings.ToLower(filepath.Ext(rel))]; !ok {
		return "", bad
	}
	full, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", bad
	}
	if r, err := filepath.Rel(root, full); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", bad
	}
	return full, nil
}

type artifactItem struct {
	Path     string    `json:"path"`
	Modified time.Time `json:"modified"`
	Size     int64     `json:"size"`
}

func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	root, err := s.artifactRoot(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []artifactItem{}
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if (ext != ".html" && ext != ".htm") || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		items = append(items, artifactItem{filepath.ToSlash(rel), info.ModTime(), info.Size()})
		return nil
	})
	sort.Slice(items, func(i, j int) bool { return items[i].Modified.After(items[j].Modified) })
	truncated := len(items) > maxArtifacts
	if truncated {
		items = items[:maxArtifacts]
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": items, "truncated": truncated})
}

func (s *Server) serveArtifact(w http.ResponseWriter, r *http.Request) {
	root, err := s.artifactRoot(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	full, err := resolveArtifact(root, r.PathValue("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, store.ErrNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeErr(w, store.ErrNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", artifactTypes[strings.ToLower(filepath.Ext(full))])
	// Opaque origin: scripts in the file cannot reach Kanbo's API as Kanbo, whether framed or opened alone.
	h.Set("Content-Security-Policy", "sandbox allow-scripts allow-popups; default-src 'self' 'unsafe-inline' data: blob:")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

