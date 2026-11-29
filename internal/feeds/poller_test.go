package feeds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
)

// pollerTestJob is one recorded enqueue call.
type pollerTestJob struct {
	kind      string
	dedupeKey string
	payload   any
}

// pollerTestEnqueuer records jobs in memory for assertions.
type pollerTestEnqueuer struct {
	mu   sync.Mutex
	jobs []pollerTestJob
}

func (f *pollerTestEnqueuer) Enqueue(ctx context.Context, kind, dedupeKey string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, pollerTestJob{kind: kind, dedupeKey: dedupeKey, payload: payload})
	return nil
}

// snapshot returns a copy of the jobs recorded so far.
func (f *pollerTestEnqueuer) snapshot() []pollerTestJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pollerTestJob(nil), f.jobs...)
}

// pollerTestFailingEnqueuer always fails so tests can prove enqueue errors
// reach the PollFeedNow caller.
type pollerTestFailingEnqueuer struct {
	err error
}

func (f *pollerTestFailingEnqueuer) Enqueue(context.Context, string, string, any) error {
	return f.err
}

// pollerTestArticle is the subset of an article row the poller tests inspect.
type pollerTestArticle struct {
	id           int64
	guid         string
	url          string
	canonicalURL string
	linkedURLs   []string
	title        string
	contentHTML  string
	contentText  string
	publishedAt  time.Time
	fetchedAt    time.Time
}

func pollerTestLoadArticles(t *testing.T, pool db.DB, feedID int64) []pollerTestArticle {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT id, guid, url, COALESCE(canonical_url, ''), linked_urls, title,
		       COALESCE(content_html, ''), COALESCE(content_text, ''),
		       published_at, fetched_at
		FROM articles
		WHERE feed_id = $1
		ORDER BY id`, feedID)
	if err != nil {
		t.Fatalf("query articles for feed %d: %v", feedID, err)
	}
	defer rows.Close()

	articles := []pollerTestArticle{}
	for rows.Next() {
		var article pollerTestArticle
		if err := rows.Scan(
			&article.id, &article.guid, &article.url, &article.canonicalURL,
			&article.linkedURLs, &article.title, &article.contentHTML,
			&article.contentText, &article.publishedAt, &article.fetchedAt,
		); err != nil {
			t.Fatalf("scan article for feed %d: %v", feedID, err)
		}
		articles = append(articles, article)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read articles for feed %d: %v", feedID, err)
	}
	return articles
}

func pollerTestFindArticle(t *testing.T, articles []pollerTestArticle, guid string) pollerTestArticle {
	t.Helper()
	for _, article := range articles {
		if article.guid == guid {
			return article
		}
	}
	t.Fatalf("article with guid %q not found among %d articles", guid, len(articles))
	return pollerTestArticle{}
}

func pollerTestCountArticles(t *testing.T, pool db.DB, feedID int64) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM articles WHERE feed_id = $1`, feedID,
	).Scan(&count); err != nil {
		t.Fatalf("count articles for feed %d: %v", feedID, err)
	}
	return count
}

// pollerTestFeedState is the subset of a feed row the poller tests inspect.
type pollerTestFeedState struct {
	etag            string
	lastModified    string
	siteURL         string
	pollIntervalSec int
	nextPollAt      sql.NullTime
	lastPolledAt    sql.NullTime
	lastError       string
	errorCount      int
}

func pollerTestLoadFeed(t *testing.T, pool db.DB, feedID int64) pollerTestFeedState {
	t.Helper()
	var state pollerTestFeedState
	err := pool.QueryRow(context.Background(), `
		SELECT COALESCE(etag, ''), COALESCE(last_modified, ''), COALESCE(site_url, ''),
		       poll_interval_sec, next_poll_at, last_polled_at,
		       COALESCE(last_error, ''), error_count
		FROM feeds
		WHERE id = $1`, feedID,
	).Scan(
		&state.etag, &state.lastModified, &state.siteURL, &state.pollIntervalSec,
		&state.nextPollAt, &state.lastPolledAt, &state.lastError, &state.errorCount,
	)
	if err != nil {
		t.Fatalf("query feed %d: %v", feedID, err)
	}
	return state
}

func pollerTestJobArticleID(t *testing.T, job pollerTestJob) int64 {
	t.Helper()
	payload, ok := job.payload.(map[string]int64)
	if !ok {
		t.Fatalf("job payload type = %T, want map[string]int64", job.payload)
	}
	articleID, ok := payload["article_id"]
	if !ok {
		t.Fatalf("job payload missing article_id: %v", payload)
	}
	return articleID
}

const pollerTestLastModified = "Wed, 27 Nov 2026 10:00:00 GMT"

const pollerTestConditionalFeed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <link>%s</link>
    <description>Conditional polling fixture</description>
    <item>
      <title>Short story</title>
      <link>%s/short-story</link>
      <guid>short-story-guid</guid>
      <pubDate>Wed, 27 Nov 2026 09:00:00 GMT</pubDate>
      <description><![CDATA[<p>Short teaser with a <a href="https://example.org/story">story link</a>.<script>alert("xss")</script></p>]]></description>
    </item>
    <item>
      <title>Long story</title>
      <link>%s/long-story</link>
      <guid>long-story-guid</guid>
      <pubDate>Wed, 27 Nov 2026 09:05:00 GMT</pubDate>
      <description><![CDATA[<p>%s</p>]]></description>
    </item>
  </channel>
</rss>
`

func TestPollerConditionalGETAndUpsert(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	var (
		mu                 sync.Mutex
		requestCount       int
		feedBody           string
		sawIfNoneMatch     string
		sawIfModifiedSince string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestCount++
		attempt := requestCount
		body := feedBody
		mu.Unlock()

		if attempt == 1 {
			w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
			w.Header().Set("ETag", `"test-etag"`)
			w.Header().Set("Last-Modified", pollerTestLastModified)
			fmt.Fprint(w, body)
			return
		}

		mu.Lock()
		sawIfNoneMatch = r.Header.Get("If-None-Match")
		sawIfModifiedSince = r.Header.Get("If-Modified-Since")
		mu.Unlock()
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	longText := strings.Repeat("Long form sentence text. ", 30)
	mu.Lock()
	feedBody = fmt.Sprintf(pollerTestConditionalFeed, srv.URL, srv.URL, srv.URL, longText)
	mu.Unlock()

	var feedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'Test Feed') RETURNING id`,
		srv.URL+"/feed",
	).Scan(&feedID); err != nil {
		t.Fatalf("insert feed: %v", err)
	}

	enqueuer := &pollerTestEnqueuer{}
	poller := NewPoller(pool, srv.Client(), enqueuer, 1)

	if err := poller.PollFeedNow(ctx, feedID); err != nil {
		t.Fatalf("first PollFeedNow: %v", err)
	}

	articles := pollerTestLoadArticles(t, pool, feedID)
	if len(articles) != 2 {
		t.Fatalf("article count after first poll = %d, want 2", len(articles))
	}
	short := pollerTestFindArticle(t, articles, "short-story-guid")
	long := pollerTestFindArticle(t, articles, "long-story-guid")

	if short.canonicalURL == "" {
		t.Error("short article canonical_url is empty")
	}
	if !slices.Contains(short.linkedURLs, "https://example.org/story") {
		t.Errorf("short article linked_urls = %v, want it to contain %q", short.linkedURLs, "https://example.org/story")
	}
	for _, article := range articles {
		if strings.Contains(strings.ToLower(article.contentHTML), "<script") {
			t.Errorf("article %q content_html still contains script markup: %q", article.guid, article.contentHTML)
		}
	}

	feedState := pollerTestLoadFeed(t, pool, feedID)
	if feedState.etag != `"test-etag"` {
		t.Errorf("feed etag = %q, want %q", feedState.etag, `"test-etag"`)
	}
	if feedState.lastModified != pollerTestLastModified {
		t.Errorf("feed last_modified = %q, want %q", feedState.lastModified, pollerTestLastModified)
	}
	if feedState.siteURL != srv.URL {
		t.Errorf("feed site_url = %q, want %q", feedState.siteURL, srv.URL)
	}

	jobs := enqueuer.snapshot()
	if len(jobs) != 2 {
		t.Fatalf("job count after first poll = %d, want 2", len(jobs))
	}
	seen := make(map[int64]bool, len(jobs))
	for _, job := range jobs {
		articleID := pollerTestJobArticleID(t, job)
		seen[articleID] = true
		var wantKind string
		switch articleID {
		case short.id:
			wantKind = "hydrate"
		case long.id:
			wantKind = "embed"
		default:
			t.Fatalf("job references unknown article id %d", articleID)
		}
		if job.kind != wantKind {
			t.Errorf("job for article %d kind = %q, want %q", articleID, job.kind, wantKind)
		}
		if wantKey := fmt.Sprintf("%s:%d", wantKind, articleID); job.dedupeKey != wantKey {
			t.Errorf("job for article %d dedupe key = %q, want %q", articleID, job.dedupeKey, wantKey)
		}
	}
	if !seen[short.id] || !seen[long.id] {
		t.Errorf("jobs reference articles %v, want both %d and %d", seen, short.id, long.id)
	}

	if err := poller.PollFeedNow(ctx, feedID); err != nil {
		t.Fatalf("second PollFeedNow: %v", err)
	}

	mu.Lock()
	gotIfNoneMatch := sawIfNoneMatch
	gotIfModifiedSince := sawIfModifiedSince
	mu.Unlock()
	if gotIfNoneMatch != `"test-etag"` {
		t.Errorf("If-None-Match = %q, want %q", gotIfNoneMatch, `"test-etag"`)
	}
	if gotIfModifiedSince != pollerTestLastModified {
		t.Errorf("If-Modified-Since = %q, want %q", gotIfModifiedSince, pollerTestLastModified)
	}
	if got := pollerTestCountArticles(t, pool, feedID); got != 2 {
		t.Errorf("article count after 304 = %d, want 2", got)
	}
	if got := len(enqueuer.snapshot()); got != 2 {
		t.Errorf("job count after 304 = %d, want 2", got)
	}
	feedState = pollerTestLoadFeed(t, pool, feedID)
	if !feedState.lastPolledAt.Valid {
		t.Error("last_polled_at is NULL after 304")
	}
}

const pollerTestUndatedFeed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Undated Feed</title>
    <link>%s</link>
    <description>No dates in this feed</description>
    <item>
      <title>Undated story</title>
      <link>https://example.com/nodate</link>
      <description><![CDATA[<p>Undated <script>alert(1)</script> story.</p>]]></description>
    </item>
  </channel>
</rss>
`

func TestPollerMalformedDatesAndBackoff(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		fmt.Fprintf(w, pollerTestUndatedFeed, "http://"+r.Host)
	})
	mux.HandleFunc("/broken", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var healthyFeedID, brokenFeedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'Undated Feed') RETURNING id`,
		srv.URL+"/ok",
	).Scan(&healthyFeedID); err != nil {
		t.Fatalf("insert healthy feed: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'Broken Feed') RETURNING id`,
		srv.URL+"/broken",
	).Scan(&brokenFeedID); err != nil {
		t.Fatalf("insert broken feed: %v", err)
	}

	poller := NewPoller(pool, srv.Client(), &pollerTestEnqueuer{}, 1)

	if err := poller.PollFeedNow(ctx, healthyFeedID); err != nil {
		t.Fatalf("PollFeedNow(healthy feed): %v", err)
	}

	articles := pollerTestLoadArticles(t, pool, healthyFeedID)
	if len(articles) != 1 {
		t.Fatalf("article count for undated feed = %d, want 1", len(articles))
	}
	article := articles[0]
	if article.guid != "https://example.com/nodate" {
		t.Errorf("guid = %q, want link fallback %q", article.guid, "https://example.com/nodate")
	}
	if article.publishedAt.IsZero() || article.fetchedAt.IsZero() {
		t.Fatalf("published_at = %v, fetched_at = %v; want both set", article.publishedAt, article.fetchedAt)
	}
	if skew := article.publishedAt.Sub(article.fetchedAt); skew < -5*time.Second || skew > 5*time.Second {
		t.Errorf("published_at differs from fetched_at by %v, want at most 5s", skew)
	}
	if strings.Contains(strings.ToLower(article.contentHTML), "<script") {
		t.Errorf("content_html still contains script markup: %q", article.contentHTML)
	}

	beforeBrokenPolls := pollerTestLoadArticles(t, pool, healthyFeedID)

	firstPollStart := time.Now()
	if err := poller.PollFeedNow(ctx, brokenFeedID); err != nil {
		t.Fatalf("PollFeedNow(broken feed) returned error instead of recording it: %v", err)
	}
	stateAfterFirst := pollerTestLoadFeed(t, pool, brokenFeedID)
	if stateAfterFirst.errorCount != 1 {
		t.Errorf("error_count after first 500 = %d, want 1", stateAfterFirst.errorCount)
	}
	if stateAfterFirst.lastError == "" {
		t.Error("last_error after first 500 is empty")
	}
	if !stateAfterFirst.nextPollAt.Valid {
		t.Fatal("next_poll_at after first 500 is NULL")
	}
	if !stateAfterFirst.nextPollAt.Time.After(firstPollStart.Add(10 * time.Minute)) {
		t.Errorf("next_poll_at after first 500 = %v, want more than 10 minutes after %v",
			stateAfterFirst.nextPollAt.Time, firstPollStart)
	}
	if stateAfterFirst.nextPollAt.Time.After(firstPollStart.Add(24*time.Hour + time.Minute)) {
		t.Errorf("next_poll_at after first 500 = %v, want at most 24h+1m after %v",
			stateAfterFirst.nextPollAt.Time, firstPollStart)
	}

	if err := poller.PollFeedNow(ctx, brokenFeedID); err != nil {
		t.Fatalf("second PollFeedNow(broken feed) returned error instead of recording it: %v", err)
	}
	stateAfterSecond := pollerTestLoadFeed(t, pool, brokenFeedID)
	if stateAfterSecond.errorCount != 2 {
		t.Errorf("error_count after second 500 = %d, want 2", stateAfterSecond.errorCount)
	}
	if !stateAfterSecond.nextPollAt.Valid {
		t.Fatal("next_poll_at after second 500 is NULL")
	}
	if !stateAfterSecond.nextPollAt.Time.After(stateAfterFirst.nextPollAt.Time) {
		t.Errorf("next_poll_at after second 500 = %v, want later than %v",
			stateAfterSecond.nextPollAt.Time, stateAfterFirst.nextPollAt.Time)
	}

	afterBrokenPolls := pollerTestLoadArticles(t, pool, healthyFeedID)
	if len(afterBrokenPolls) != len(beforeBrokenPolls) {
		t.Fatalf("healthy feed article count changed from %d to %d after broken-feed polls",
			len(beforeBrokenPolls), len(afterBrokenPolls))
	}
	for i := range beforeBrokenPolls {
		before, after := beforeBrokenPolls[i], afterBrokenPolls[i]
		if after.id != before.id || after.guid != before.guid ||
			after.contentHTML != before.contentHTML || after.contentText != before.contentText ||
			!after.publishedAt.Equal(before.publishedAt) {
			t.Errorf("healthy feed article %d changed after broken-feed polls", before.id)
		}
	}
}

func TestPollerReturnsEnqueueError(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Enqueue Error Feed</title>
    <link>http://%s</link>
    <description>fixture</description>
    <item>
      <title>Long enough</title>
      <link>http://%s/one</link>
      <guid>one-guid</guid>
      <description><![CDATA[<p>%s</p>]]></description>
    </item>
  </channel>
</rss>
`, r.Host, r.Host, strings.Repeat("Readable prose. ", 40))
	}))
	defer srv.Close()

	var feedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'Enqueue Error Feed') RETURNING id`,
		srv.URL+"/feed",
	).Scan(&feedID); err != nil {
		t.Fatalf("insert feed: %v", err)
	}

	enqueueErr := errors.New("queue unavailable")
	poller := NewPoller(pool, srv.Client(), &pollerTestFailingEnqueuer{err: enqueueErr}, 1)
	if err := poller.PollFeedNow(ctx, feedID); !errors.Is(err, enqueueErr) {
		t.Fatalf("PollFeedNow error = %v, want %v", err, enqueueErr)
	}
	if got := pollerTestCountArticles(t, pool, feedID); got != 1 {
		t.Errorf("article count after enqueue failure = %d, want 1", got)
	}
}

func TestPollerErrorBackoffDoublesAndCaps(t *testing.T) {
	cases := []struct {
		errorCount int
		want       int
	}{
		{0, 900},
		{1, 900},
		{2, 1800},
		{3, 3600},
		{4, 7200},
		{5, 14400},
		{6, 28800},
		{7, 57600},
		{8, 86400},
		{9, 86400},
		{64, 86400},
	}
	for _, tc := range cases {
		if got := pollerErrorBackoffSeconds(tc.errorCount); got != tc.want {
			t.Errorf("pollerErrorBackoffSeconds(%d) = %d, want %d", tc.errorCount, got, tc.want)
		}
	}
}

func TestPollerRunCancelledContext(t *testing.T) {
	pool := db.NewTestPool(t)

	poller := NewPoller(pool, http.DefaultClient, &pollerTestEnqueuer{}, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- poller.Run(ctx)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run returned nil error for an already-cancelled context")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return within 5s of context cancellation")
	}
}

// TestPollerRejectsUnsafeArticleURLs proves a feed item whose link uses a
// script or data scheme is never stored as the article URL.
func TestPollerRejectsUnsafeArticleURLs(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Unsafe Links</title>
    <link>http://%s</link>
    <description>fixture</description>
    <item>
      <title>Script link</title>
      <link>javascript:alert(1)</link>
      <guid>script-link</guid>
      <description><![CDATA[<p>%s</p>]]></description>
    </item>
    <item>
      <title>Data link</title>
      <link>data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==</link>
      <guid>data-link</guid>
      <description><![CDATA[<p>%s</p>]]></description>
    </item>
  </channel>
</rss>
`, r.Host, strings.Repeat("Readable prose. ", 40), strings.Repeat("Readable prose. ", 40))
	}))
	defer srv.Close()

	var feedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'Unsafe Links') RETURNING id`,
		srv.URL+"/feed",
	).Scan(&feedID); err != nil {
		t.Fatalf("insert feed: %v", err)
	}

	poller := NewPoller(pool, srv.Client(), &pollerTestEnqueuer{}, 1)
	if err := poller.PollFeedNow(ctx, feedID); err != nil {
		t.Fatalf("PollFeedNow: %v", err)
	}

	articles := pollerTestLoadArticles(t, pool, feedID)
	if len(articles) != 2 {
		t.Fatalf("article count = %d, want 2", len(articles))
	}
	for _, article := range articles {
		lowerURL := strings.ToLower(article.url)
		if strings.HasPrefix(lowerURL, "javascript:") || strings.HasPrefix(lowerURL, "data:") {
			t.Errorf("article %q stored unsafe url %q", article.guid, article.url)
		}
		if !strings.HasPrefix(lowerURL, "http://") && !strings.HasPrefix(lowerURL, "https://") {
			t.Errorf("article %q url = %q, want an http(s) fallback or empty", article.guid, article.url)
		}
		if article.canonicalURL != "" && !strings.HasPrefix(strings.ToLower(article.canonicalURL), "http") {
			t.Errorf("article %q canonical_url = %q, want empty or http(s)", article.guid, article.canonicalURL)
		}
	}
}

// TestPollerPreservesCustomFeedTitle proves a successful poll only auto-titles
// feeds that still carry their URL fallback title.
func TestPollerPreservesCustomFeedTitle(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Publisher Original Name</title>
    <link>http://%s</link>
    <description>fixture</description>
    <item>
      <title>Title story</title>
      <link>http://%s/title-story</link>
      <guid>title-guid</guid>
      <description><![CDATA[<p>Short teaser.</p>]]></description>
    </item>
  </channel>
</rss>
`, r.Host, r.Host)
	}))
	defer srv.Close()

	var customFeedID, defaultFeedID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, 'My Custom Feed Name') RETURNING id`,
		srv.URL+"/custom",
	).Scan(&customFeedID); err != nil {
		t.Fatalf("insert custom-titled feed: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ($1, $1) RETURNING id`,
		srv.URL+"/default",
	).Scan(&defaultFeedID); err != nil {
		t.Fatalf("insert default-titled feed: %v", err)
	}

	poller := NewPoller(pool, srv.Client(), &pollerTestEnqueuer{}, 1)
	for _, feedID := range []int64{customFeedID, defaultFeedID} {
		if err := poller.PollFeedNow(ctx, feedID); err != nil {
			t.Fatalf("PollFeedNow(%d): %v", feedID, err)
		}
	}

	var customTitle, defaultTitle string
	if err := pool.QueryRow(ctx, `SELECT title FROM feeds WHERE id = $1`, customFeedID).Scan(&customTitle); err != nil {
		t.Fatalf("read custom feed title: %v", err)
	}
	if customTitle != "My Custom Feed Name" {
		t.Errorf("custom feed title = %q, want %q", customTitle, "My Custom Feed Name")
	}
	if err := pool.QueryRow(ctx, `SELECT title FROM feeds WHERE id = $1`, defaultFeedID).Scan(&defaultTitle); err != nil {
		t.Fatalf("read default feed title: %v", err)
	}
	if defaultTitle != "Publisher Original Name" {
		t.Errorf("default feed title = %q, want %q", defaultTitle, "Publisher Original Name")
	}
}
