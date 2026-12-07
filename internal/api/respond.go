package api

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// WriteJSON writes v as a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(payload, '\n'))
}

// WriteError writes a JSON error envelope with the given status code.
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]string{"error": message})
}

// receiveShare handles installed share targets whose service worker is not
// controlling the navigation yet. Do not reflect the form in HTTP headers:
// redirect response headers may also be recorded by a reverse proxy.
func receiveShare(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid share form", http.StatusBadRequest)
		return
	}
	params := url.Values{"share": {"1"}}
	for _, field := range []string{"url", "title", "text"} {
		if value := r.PostForm.Get(field); value != "" {
			params.Set(field, value)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><meta http-equiv="refresh" content="0;url=/#`+html.EscapeString(params.Encode())+`"><title>Opening Edition</title>`)
}

// SPAHandler serves the single-page app from spaFS. Requests for /api/ paths
// always get a JSON 404, existing files are served as-is, and missing paths
// without a file extension fall back to index.html so client-side routes work.
func SPAHandler(spaFS fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "..") {
			http.NotFound(w, r)
			return
		}

		cleanPath := path.Clean("/" + r.URL.Path)
		if cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/") {
			WriteError(w, http.StatusNotFound, "not found")
			return
		}

		relPath := strings.TrimPrefix(cleanPath, "/")
		if relPath == "" {
			serveSPAFile(w, r, spaFS, "index.html")
			return
		}

		if info, err := fs.Stat(spaFS, relPath); err == nil && !info.IsDir() {
			serveSPAFile(w, r, spaFS, relPath)
			return
		}

		if path.Ext(relPath) == "" {
			serveSPAFile(w, r, spaFS, "index.html")
			return
		}

		http.NotFound(w, r)
	})
}

// serveSPAFile serves a single file from spaFS with a content type derived
// from its extension and PWA-safe cache headers.
func serveSPAFile(w http.ResponseWriter, r *http.Request, spaFS fs.FS, name string) {
	payload, err := fs.ReadFile(spaFS, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	ext := path.Ext(name)
	switch ext {
	case ".webmanifest":
		w.Header().Set("Content-Type", "application/manifest+json")
	default:
		if contentType := mime.TypeByExtension(ext); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
	}

	switch {
	case name == "sw.js" || name == "manifest.webmanifest" || name == "index.html" || name == "precache-manifest.json":
		w.Header().Set("Cache-Control", "no-cache")
	case strings.HasPrefix(name, "assets/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(payload))
}
