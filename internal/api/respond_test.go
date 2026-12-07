package api_test

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/obra/edition/internal/api"
)

func TestSPAHandlerPWACacheAndContentHeaders(t *testing.T) {
	spa := api.SPAHandler(fstest.MapFS{
		"index.html":           &fstest.MapFile{Data: []byte("<!doctype html>")},
		"sw.js":                &fstest.MapFile{Data: []byte("self.addEventListener('fetch',()=>{});")},
		"manifest.webmanifest": &fstest.MapFile{Data: []byte(`{"name":"Edition"}`)},
		"assets/app-123.js":    &fstest.MapFile{Data: []byte("console.log('ok')")},
	})

	cases := []struct {
		path      string
		wantCache string
		wantType  string
	}{
		{path: "/", wantCache: "no-cache"},
		{path: "/sw.js", wantCache: "no-cache"},
		{path: "/manifest.webmanifest", wantCache: "no-cache", wantType: "application/manifest+json"},
		{path: "/assets/app-123.js", wantCache: "public, max-age=31536000, immutable"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			spa.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", tc.path, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Errorf("GET %s Cache-Control = %q, want %q", tc.path, got, tc.wantCache)
			}
			if tc.wantType != "" {
				if got := rec.Header().Get("Content-Type"); got != tc.wantType {
					t.Errorf("GET %s Content-Type = %q, want %q", tc.path, got, tc.wantType)
				}
			}
		})
	}
}

func TestShareFormFallbackKeepsFieldsOutOfHTTPHeaders(t *testing.T) {
	router := api.NewRouter(api.RouterDeps{})
	form := url.Values{
		"url":   {"https://example.test/synthetic?x=1&y=2"},
		"title": {`Synthetic "title" <tag>`},
		"text":  {"Synthetic text"},
	}
	req := httptest.NewRequest(http.MethodPost, "/share", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" ||
		rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Location") != "" {
		t.Fatalf("unexpected share handoff: %d %v", rec.Code, rec.Header())
	}
	form.Set("share", "1")
	if !strings.Contains(html.UnescapeString(rec.Body.String()), `content="0;url=/#`+form.Encode()+`"`) {
		t.Fatal("handoff did not encode the expected form as a local fragment")
	}

	req = httptest.NewRequest(http.MethodPost, "/share", strings.NewReader("url="+strings.Repeat("a", 2<<20)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("oversized form returned %d", rec.Code)
	}
}
