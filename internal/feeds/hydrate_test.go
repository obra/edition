package feeds

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/obra/edition/internal/db"
)

func seedArticle(t *testing.T, pool db.DB, articleURL string, linkedURLs []string, contentText string) int64 {
	t.Helper()
	ctx := context.Background()
	if linkedURLs == nil {
		linkedURLs = []string{}
	}

	var feedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, $1) RETURNING id`,
		articleURL+"/feed",
	).Scan(&feedID); err != nil {
		t.Fatalf("insert feed: %v", err)
	}

	var articleID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, linked_urls, title, content_text, published_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		RETURNING id`,
		feedID, "guid:"+articleURL, articleURL, linkedURLs, "Test article", contentText,
	).Scan(&articleID); err != nil {
		t.Fatalf("insert article: %v", err)
	}
	return articleID
}

type articleState struct {
	extractionStatus string
	extractedHTML    string
	extractedText    string
	contentText      string
}

func loadArticleState(t *testing.T, pool db.DB, articleID int64) articleState {
	t.Helper()
	var state articleState
	err := pool.QueryRow(context.Background(), `
		SELECT extraction_status,
		       COALESCE(extracted_html, ''),
		       COALESCE(extracted_text, ''),
		       COALESCE(content_text, '')
		FROM articles WHERE id = $1`, articleID,
	).Scan(&state.extractionStatus, &state.extractedHTML, &state.extractedText, &state.contentText)
	if err != nil {
		t.Fatalf("query article %d: %v", articleID, err)
	}
	return state
}

// readablePage renders a realistic article page with navigation, ads, and a
// script around a long article body containing sentinel.
func readablePage(sentinel string) string {
	const paragraph = "The workshop shelves are crowded with half-finished radios, brass fittings, and glass tubes that glow with a warm orange light. Every clock on the bench tells a slightly different story about the passage of time, and the owner insists that each one keeps better time than the phone in his pocket."

	var body strings.Builder
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&body, "<p>%s</p>\n", paragraph)
	}
	fmt.Fprintf(&body, "<p>The project on the bench right now is called %s, and it has taken over most of the free space in the room.</p>\n", sentinel)

	return `<!doctype html>
<html>
<head><title>Nixie tube workshop</title><script>window.tracker = "bad";</script></head>
<body>
<header><nav><a href="/">Home</a><a href="/about">About</a></nav></header>
<div class="ad-banner">Advertisement: buy a new soldering iron today!</div>
<article>
<h1>A workshop full of glowing clocks</h1>
` + body.String() + `</article>
<aside class="sidebar"><p>Related posts you may enjoy reading later.</p></aside>
<footer><p>Copyright 2026</p></footer>
</body>
</html>`
}

func TestShouldHydrateAndTargetURL(t *testing.T) {
	pool := db.NewTestPool(t)
	h := NewHydrator(pool, http.DefaultClient)

	hydrateCases := []struct {
		name string
		text string
		want bool
	}{
		{"empty", "", true},
		{"whitespace only", "  \n\t  ", true},
		{"399 characters", strings.Repeat("a", 399), true},
		{"400 characters", strings.Repeat("a", 400), false},
	}
	for _, tc := range hydrateCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.ShouldHydrate(tc.text); got != tc.want {
				t.Errorf("ShouldHydrate(%d characters) = %v, want %v", len(tc.text), got, tc.want)
			}
		})
	}

	const articleURL = "https://example.com/article"
	targetCases := []struct {
		name       string
		linkedURLs []string
		want       string
	}{
		{"no linked URLs", nil, articleURL},
		{"empty linked URLs", []string{}, articleURL},
		{"first linked URL", []string{"https://example.com/linked", "https://example.com/other"}, "https://example.com/linked"},
		{"first non-empty linked URL", []string{"", "https://example.com/linked", "https://example.com/other"}, "https://example.com/linked"},
	}
	for _, tc := range targetCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.TargetURL(articleURL, tc.linkedURLs); got != tc.want {
				t.Errorf("TargetURL(%q) = %q, want %q", tc.linkedURLs, got, tc.want)
			}
		})
	}
}

func TestHydrateArticleExtractsReadableContent(t *testing.T) {
	pool := db.NewTestPool(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/article" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, readablePage("NIXIE_TUBE_PROSE_SENTINEL"))
	}))
	defer srv.Close()

	articleID := seedArticle(t, pool, srv.URL+"/article", nil, "short teaser")
	h := NewHydrator(pool, srv.Client())

	if err := h.HydrateArticle(context.Background(), articleID); err != nil {
		t.Fatalf("HydrateArticle: %v", err)
	}

	state := loadArticleState(t, pool, articleID)
	if state.extractionStatus != "ok" {
		t.Errorf("extraction_status = %q, want %q", state.extractionStatus, "ok")
	}
	if !strings.Contains(state.extractedText, "NIXIE_TUBE_PROSE_SENTINEL") {
		t.Errorf("extracted_text is missing sentinel: %q", state.extractedText)
	}
	if strings.TrimSpace(state.extractedHTML) == "" {
		t.Error("extracted_html is empty")
	}
	if strings.Contains(strings.ToLower(state.extractedHTML), "<script") {
		t.Errorf("extracted_html contains script markup: %q", state.extractedHTML)
	}
	if strings.Contains(state.extractedText, "Advertisement: buy a new soldering iron") {
		t.Errorf("extracted_text kept page chrome instead of only readable content: %q", state.extractedText)
	}
	if state.contentText != "short teaser" {
		t.Errorf("content_text = %q, want original %q", state.contentText, "short teaser")
	}
}

func TestHydrateArticleLinkblogFollowsLinkedURL(t *testing.T) {
	pool := db.NewTestPool(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/techmeme", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><html><body><h1>Techmeme</h1><p>Aggregated links from around the web.</p></body></html>`)
	})
	mux.HandleFunc("/story", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, readablePage("LINKBLOG_STORY_SENTINEL"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	articleID := seedArticle(t, pool, srv.URL+"/techmeme", []string{srv.URL + "/story"}, "aggregator teaser")
	h := NewHydrator(pool, srv.Client())

	if err := h.HydrateArticle(context.Background(), articleID); err != nil {
		t.Fatalf("HydrateArticle: %v", err)
	}

	state := loadArticleState(t, pool, articleID)
	if state.extractionStatus != "ok" {
		t.Errorf("extraction_status = %q, want %q", state.extractionStatus, "ok")
	}
	if !strings.Contains(state.extractedText, "LINKBLOG_STORY_SENTINEL") {
		t.Errorf("extracted_text is missing linked-story sentinel: %q", state.extractedText)
	}
}

func TestHydrateArticlePaywallOr403GracefulFallback(t *testing.T) {
	pool := db.NewTestPool(t)

	t.Run("403 response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "<html><body><p>Subscribe to read this story.</p></body></html>")
		}))
		defer srv.Close()

		articleID := seedArticle(t, pool, srv.URL+"/paywall", nil, "ORIGINAL_PROSE_SENTINEL")
		h := NewHydrator(pool, srv.Client())

		if err := h.HydrateArticle(context.Background(), articleID); err != nil {
			t.Fatalf("HydrateArticle returned error for 403: %v", err)
		}

		state := loadArticleState(t, pool, articleID)
		if state.extractionStatus != "failed" {
			t.Errorf("extraction_status = %q, want %q", state.extractionStatus, "failed")
		}
		if state.contentText != "ORIGINAL_PROSE_SENTINEL" {
			t.Errorf("content_text = %q, want original", state.contentText)
		}
		if state.extractedHTML != "" || state.extractedText != "" {
			t.Errorf("extracted columns changed on fallback: html=%q text=%q", state.extractedHTML, state.extractedText)
		}
	})

	t.Run("non-HTML content type", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/pdf")
			fmt.Fprint(w, "%PDF-1.7 pretend payload")
		}))
		defer srv.Close()

		articleID := seedArticle(t, pool, srv.URL+"/paper.pdf", nil, "ORIGINAL_PROSE_SENTINEL")
		h := NewHydrator(pool, srv.Client())

		if err := h.HydrateArticle(context.Background(), articleID); err != nil {
			t.Fatalf("HydrateArticle returned error for PDF: %v", err)
		}

		state := loadArticleState(t, pool, articleID)
		if state.extractionStatus != "failed" {
			t.Errorf("extraction_status = %q, want %q", state.extractionStatus, "failed")
		}
		if state.contentText != "ORIGINAL_PROSE_SENTINEL" {
			t.Errorf("content_text = %q, want original", state.contentText)
		}
	})
}

func TestHydrateArticleTransportErrorGracefulFallback(t *testing.T) {
	pool := db.NewTestPool(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, readablePage("UNREACHABLE_SENTINEL"))
	}))
	articleURL := srv.URL + "/article"
	srv.Close()

	articleID := seedArticle(t, pool, articleURL, nil, "original body")
	h := NewHydrator(pool, http.DefaultClient)

	if err := h.HydrateArticle(context.Background(), articleID); err != nil {
		t.Fatalf("HydrateArticle returned error for transport failure: %v", err)
	}

	state := loadArticleState(t, pool, articleID)
	if state.extractionStatus != "failed" {
		t.Errorf("extraction_status = %q, want %q", state.extractionStatus, "failed")
	}
	if state.contentText != "original body" {
		t.Errorf("content_text = %q, want original", state.contentText)
	}
}

func TestHydrateArticleMissingArticleReturnsError(t *testing.T) {
	pool := db.NewTestPool(t)
	h := NewHydrator(pool, http.DefaultClient)

	if err := h.HydrateArticle(context.Background(), 987654321); err == nil {
		t.Fatal("HydrateArticle returned nil error for a missing article")
	}
}
