package service_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/service"
)

// recordingPoller fakes model.FeedPollerTrigger and reports every requested
// feed id on a buffered channel so tests can prove the poll was triggered
// without blocking the service's background goroutine.
type recordingPoller struct {
	calls chan int64
}

func newRecordingPoller() *recordingPoller {
	return &recordingPoller{calls: make(chan int64, 8)}
}

func (p *recordingPoller) PollFeedNow(ctx context.Context, feedID int64) error {
	select {
	case p.calls <- feedID:
	default:
	}
	return nil
}

func (p *recordingPoller) waitForCall(t *testing.T, wantID int64) {
	t.Helper()
	select {
	case got := <-p.calls:
		if got != wantID {
			t.Fatalf("PollFeedNow called with feed %d, want %d", got, wantID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("PollFeedNow was not called for feed %d within 5s", wantID)
	}
}

// fakeDiscoverer records calls and returns fixed discovery results.
type fakeDiscoverer struct {
	feeds []model.DiscoveredFeed
	err   error
	calls int
	url   string
}

func (d *fakeDiscoverer) Discover(ctx context.Context, rawURL string) ([]model.DiscoveredFeed, error) {
	d.calls++
	d.url = rawURL
	return d.feeds, d.err
}

// fakeOPMLCodec records the streams it receives and returns fixed results.
type fakeOPMLCodec struct {
	importCount int
	imported    string
	importCalls int
	exported    string
	exportCalls int
}

func (c *fakeOPMLCodec) ImportOPML(ctx context.Context, r io.Reader) (int, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	c.importCalls++
	c.imported = string(body)
	return c.importCount, nil
}

func (c *fakeOPMLCodec) ExportOPML(ctx context.Context, w io.Writer) error {
	c.exportCalls++
	_, err := io.WriteString(w, c.exported)
	return err
}

func queryID(t *testing.T, ctx context.Context, pool db.DB, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return id
}

func TestCreateUpdateDeleteFeedAndHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	poller := newRecordingPoller()
	svc := service.NewFeedService(pool, nil, poller, nil)

	feed, err := svc.CreateFeed(ctx, "  https://example.com/feed.xml  ", "  Example Feed  ", nil)
	if err != nil {
		t.Fatalf("CreateFeed: %v", err)
	}
	if feed.ID == 0 {
		t.Fatal("CreateFeed returned id 0")
	}
	if want := "https://example.com/feed.xml"; feed.URL != want {
		t.Errorf("created URL = %q, want %q", feed.URL, want)
	}
	if want := "Example Feed"; feed.Title != want {
		t.Errorf("created Title = %q, want %q", feed.Title, want)
	}
	if feed.Kind != "rss" {
		t.Errorf("created Kind = %q, want rss", feed.Kind)
	}
	if feed.CategoryID != nil || feed.CategoryName != "" {
		t.Errorf("created CategoryID = %v, CategoryName = %q, want both empty", feed.CategoryID, feed.CategoryName)
	}
	if feed.UnreadCount != 0 {
		t.Errorf("created UnreadCount = %d, want 0", feed.UnreadCount)
	}
	if feed.Paused {
		t.Error("created feed is paused, want active")
	}

	if _, err := svc.CreateFeed(ctx, "https://example.com/feed.xml", "Duplicate", nil); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("CreateFeed with duplicate URL error = %v, want ErrConflict", err)
	}

	poller.waitForCall(t, feed.ID)

	newTitle := "Renamed Feed"
	paused := true
	updated, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{Title: &newTitle, Paused: &paused})
	if err != nil {
		t.Fatalf("UpdateFeed: %v", err)
	}
	if updated.Title != newTitle {
		t.Errorf("updated Title = %q, want %q", updated.Title, newTitle)
	}
	if !updated.Paused {
		t.Error("updated feed is not paused, want paused")
	}
	if updated.CategoryID != nil || updated.CategoryName != "" {
		t.Errorf("updated CategoryID = %v, CategoryName = %q, want both empty", updated.CategoryID, updated.CategoryName)
	}

	health, err := svc.GetHealth(ctx)
	if err != nil {
		t.Fatalf("GetHealth on empty pipeline: %v", err)
	}
	if !health.DBOK {
		t.Error("empty-pipeline DBOK = false, want true")
	}
	if health.Status != "ok" {
		t.Errorf("empty-pipeline Status = %q, want ok", health.Status)
	}
	if health.PendingJobs != 0 {
		t.Errorf("empty-pipeline PendingJobs = %d, want 0", health.PendingJobs)
	}
	if health.FeedCount != 1 {
		t.Errorf("empty-pipeline FeedCount = %d, want 1", health.FeedCount)
	}
	if health.ArticleCount != 0 {
		t.Errorf("empty-pipeline ArticleCount = %d, want 0", health.ArticleCount)
	}
	if health.LastClusterRun != nil {
		t.Errorf("empty-pipeline LastClusterRun = %v, want nil", health.LastClusterRun)
	}

	queryID(t, ctx, pool, `
		INSERT INTO jobs (kind, payload) VALUES ('poll_feed', '{}')
		RETURNING id`)
	queryID(t, ctx, pool, `
		INSERT INTO articles (feed_id, guid, url, title, published_at)
		VALUES ($1, 'guid-1', 'https://example.com/article-1', 'First article', now())
		RETURNING id`, feed.ID)
	clusterTime := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	queryID(t, ctx, pool, `
		INSERT INTO story_clusters (headline, first_published_at, last_published_at, updated_at)
		VALUES ('Cluster headline', $1, $1, $1)
		RETURNING id`, clusterTime)

	health, err = svc.GetHealth(ctx)
	if err != nil {
		t.Fatalf("GetHealth with pipeline data: %v", err)
	}
	if !health.DBOK {
		t.Error("DBOK = false, want true")
	}
	if health.Status != "ok" {
		t.Errorf("Status = %q, want ok", health.Status)
	}
	if health.PendingJobs != 1 {
		t.Errorf("PendingJobs = %d, want 1", health.PendingJobs)
	}
	if health.FeedCount != 1 {
		t.Errorf("FeedCount = %d, want 1", health.FeedCount)
	}
	if health.ArticleCount != 1 {
		t.Errorf("ArticleCount = %d, want 1", health.ArticleCount)
	}
	if health.LastClusterRun == nil {
		t.Fatal("LastClusterRun = nil, want the cluster's updated_at")
	}
	if !health.LastClusterRun.Equal(clusterTime) {
		t.Errorf("LastClusterRun = %v, want %v", health.LastClusterRun, clusterTime)
	}

	second, err := svc.CreateFeed(ctx, "https://example.com/second.xml", "alpha second", nil)
	if err != nil {
		t.Fatalf("CreateFeed second feed: %v", err)
	}

	feeds, err := svc.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("ListFeeds: %v", err)
	}
	if len(feeds) != 2 {
		t.Fatalf("ListFeeds returned %d feeds, want 2", len(feeds))
	}
	if feeds[0].ID != second.ID || feeds[0].Title != "alpha second" {
		t.Errorf("feeds[0] = {%d %q}, want {%d %q} (case-insensitive title order)",
			feeds[0].ID, feeds[0].Title, second.ID, "alpha second")
	}
	if feeds[1].ID != feed.ID || feeds[1].Title != newTitle {
		t.Errorf("feeds[1] = {%d %q}, want {%d %q}", feeds[1].ID, feeds[1].Title, feed.ID, newTitle)
	}
	if feeds[1].UnreadCount != 1 {
		t.Errorf("feeds[1].UnreadCount = %d, want 1", feeds[1].UnreadCount)
	}
	if !feeds[1].Paused {
		t.Error("feeds[1].Paused = false, want true")
	}

	if err := svc.DeleteFeed(ctx, feed.ID); err != nil {
		t.Fatalf("DeleteFeed: %v", err)
	}
	if err := svc.DeleteFeed(ctx, second.ID); err != nil {
		t.Fatalf("DeleteFeed second feed: %v", err)
	}
	feeds, err = svc.ListFeeds(ctx)
	if err != nil {
		t.Fatalf("ListFeeds after delete: %v", err)
	}
	if len(feeds) != 0 {
		t.Errorf("ListFeeds after delete returned %d feeds, want 0", len(feeds))
	}
	if err := svc.DeleteFeed(ctx, feed.ID); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("second DeleteFeed error = %v, want ErrNotFound", err)
	}
}

func TestFeedValidationAndCategoryUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	svc := service.NewFeedService(pool, nil, nil, nil)

	if _, err := svc.CreateFeed(ctx, "   ", "Blank", nil); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("CreateFeed with blank URL error = %v, want ErrInvalidInput", err)
	}

	missingCategory := int64(999999)
	if _, err := svc.CreateFeed(ctx, "https://example.com/orphan.xml", "Orphan", &missingCategory); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("CreateFeed with unknown category error = %v, want ErrInvalidInput", err)
	}

	categoryID := queryID(t, ctx, pool, `INSERT INTO categories (name) VALUES ('Tech') RETURNING id`)
	feed, err := svc.CreateFeed(ctx, "https://example.com/tech.xml", "   ", &categoryID)
	if err != nil {
		t.Fatalf("CreateFeed with category: %v", err)
	}
	if want := "https://example.com/tech.xml"; feed.Title != want {
		t.Errorf("Title with blank input = %q, want the URL %q", feed.Title, want)
	}
	if feed.CategoryID == nil || *feed.CategoryID != categoryID {
		t.Errorf("CategoryID = %v, want %d", feed.CategoryID, categoryID)
	}
	if feed.CategoryName != "Tech" {
		t.Errorf("CategoryName = %q, want Tech", feed.CategoryName)
	}

	blank := "   "
	if _, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{Title: &blank}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("UpdateFeed with blank title error = %v, want ErrInvalidInput", err)
	}

	cleared, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{ClearCategory: true})
	if err != nil {
		t.Fatalf("UpdateFeed clearCategory: %v", err)
	}
	if cleared.CategoryID != nil || cleared.CategoryName != "" {
		t.Errorf("after clearCategory CategoryID = %v, CategoryName = %q, want both empty", cleared.CategoryID, cleared.CategoryName)
	}

	set, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{CategoryID: &categoryID})
	if err != nil {
		t.Fatalf("UpdateFeed set category: %v", err)
	}
	if set.CategoryID == nil || *set.CategoryID != categoryID || set.CategoryName != "Tech" {
		t.Errorf("after setting category CategoryID = %v, CategoryName = %q, want %d Tech", set.CategoryID, set.CategoryName, categoryID)
	}

	precedence, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{CategoryID: &categoryID, ClearCategory: true})
	if err != nil {
		t.Fatalf("UpdateFeed clearCategory precedence: %v", err)
	}
	if precedence.CategoryID != nil || precedence.CategoryName != "" {
		t.Errorf("clearCategory with categoryID supplied left CategoryID = %v, CategoryName = %q, want both empty",
			precedence.CategoryID, precedence.CategoryName)
	}

	noop, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{})
	if err != nil {
		t.Fatalf("UpdateFeed with no fields: %v", err)
	}
	if noop.ID != feed.ID || noop.Title != feed.Title {
		t.Errorf("no-field update returned {%d %q}, want {%d %q}", noop.ID, noop.Title, feed.ID, feed.Title)
	}

	title := "Missing"
	if _, err := svc.UpdateFeed(ctx, int64(9999999), service.FeedUpdate{Title: &title}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("UpdateFeed missing feed error = %v, want ErrNotFound", err)
	}
}

func TestUpdateFeedURLAndCategoryName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	poller := newRecordingPoller()
	svc := service.NewFeedService(pool, nil, poller, nil)

	feed, err := svc.CreateFeed(ctx, "https://old.example/rss.xml", "Example", nil)
	if err != nil {
		t.Fatalf("CreateFeed: %v", err)
	}
	poller.waitForCall(t, feed.ID)

	other, err := svc.CreateFeed(ctx, "https://other.example/rss.xml", "Other", nil)
	if err != nil {
		t.Fatalf("CreateFeed other: %v", err)
	}
	poller.waitForCall(t, other.ID)

	// Seed HTTP cache and error state to verify changing URL resets them, while
	// submitting the unchanged URL preserves them.
	if _, err := pool.Exec(ctx, `
		UPDATE feeds
		SET etag = '"v1"', last_modified = 'Mon, 01 Jan 2026 00:00:00 GMT',
		    last_error = 'timeout', error_count = 3
		WHERE id = $1`, feed.ID); err != nil {
		t.Fatalf("seed feed cache state: %v", err)
	}

	sameURL := "https://old.example/rss.xml"
	unchanged, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{URL: &sameURL})
	if err != nil {
		t.Fatalf("UpdateFeed unchanged URL: %v", err)
	}
	if unchanged.ETag != `"v1"` || unchanged.ErrorCount != 3 || unchanged.LastError != "timeout" {
		t.Fatalf("unchanged URL wiped state: etag=%q errCount=%d lastErr=%q", unchanged.ETag, unchanged.ErrorCount, unchanged.LastError)
	}

	for _, bad := range []string{"   ", "javascript:alert(1)", "ftp://example.com/feed.xml"} {
		badURL := bad
		if _, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{URL: &badURL}); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("UpdateFeed(%q) error = %v, want ErrInvalidInput", bad, err)
		}
	}

	dupURL := other.URL
	if _, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{URL: &dupURL}); !errors.Is(err, service.ErrConflict) {
		t.Errorf("UpdateFeed duplicate URL error = %v, want ErrConflict", err)
	}

	newURL := "  https://new.example/atom.xml  "
	newCategory := "  Newsletters  "
	updated, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{
		URL:          &newURL,
		CategoryName: &newCategory,
	})
	if err != nil {
		t.Fatalf("UpdateFeed URL + CategoryName: %v", err)
	}
	if updated.URL != "https://new.example/atom.xml" {
		t.Errorf("updated URL = %q, want https://new.example/atom.xml", updated.URL)
	}
	if updated.ETag != "" || updated.LastModified != "" || updated.LastError != "" || updated.ErrorCount != 0 {
		t.Errorf("URL change did not clear cache/error state: %+v", updated)
	}
	if updated.CategoryID == nil || updated.CategoryName != "Newsletters" {
		t.Errorf("updated category = (%v, %q), want non-nil Newsletters", updated.CategoryID, updated.CategoryName)
	}
	poller.waitForCall(t, feed.ID)

	// Reusing an existing category name (even with different casing) attaches to
	// the same category ID without creating a near-duplicate.
	reuseName := "newsletters"
	otherUpdated, err := svc.UpdateFeed(ctx, other.ID, service.FeedUpdate{CategoryName: &reuseName})
	if err != nil {
		t.Fatalf("UpdateFeed reuse CategoryName: %v", err)
	}
	if otherUpdated.CategoryID == nil || *otherUpdated.CategoryID != *updated.CategoryID || otherUpdated.CategoryName != "Newsletters" {
		t.Errorf("reused category = (%v, %q), want (%v, Newsletters)", otherUpdated.CategoryID, otherUpdated.CategoryName, updated.CategoryID)
	}

	blankCat := "   "
	if _, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{CategoryName: &blankCat}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("UpdateFeed blank CategoryName error = %v, want ErrInvalidInput", err)
	}

	// Updating a missing feed must not create an orphan category row.
	orphanCat := "NeverCreated"
	if _, err := svc.UpdateFeed(ctx, int64(9999999), service.FeedUpdate{CategoryName: &orphanCat}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("UpdateFeed missing feed with CategoryName error = %v, want ErrNotFound", err)
	}
	var orphanCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM categories WHERE name = $1`, orphanCat).Scan(&orphanCount); err != nil {
		t.Fatalf("count orphan categories: %v", err)
	}
	if orphanCount != 0 {
		t.Errorf("orphan category count = %d, want 0", orphanCount)
	}

	cleared, err := svc.UpdateFeed(ctx, feed.ID, service.FeedUpdate{CategoryName: &reuseName, ClearCategory: true})
	if err != nil {
		t.Fatalf("UpdateFeed ClearCategory precedence over CategoryName: %v", err)
	}
	if cleared.CategoryID != nil || cleared.CategoryName != "" {
		t.Errorf("cleared category = (%v, %q), want nil/empty", cleared.CategoryID, cleared.CategoryName)
	}
}

// TestCreateFeedRejectsNonHTTPURLs proves feed subscriptions only accept
// absolute http and https URLs.
func TestCreateFeedRejectsNonHTTPURLs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	svc := service.NewFeedService(pool, nil, nil, nil)

	for _, rawURL := range []string{
		"javascript:alert(1)",
		"data:text/html,hi",
		"ftp://example.com/feed",
		"example.com/feed",
	} {
		if _, err := svc.CreateFeed(ctx, rawURL, "Unsafe", nil); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("CreateFeed(%q) error = %v, want ErrInvalidInput", rawURL, err)
		}
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM feeds`).Scan(&count); err != nil {
		t.Fatalf("count feeds: %v", err)
	}
	if count != 0 {
		t.Errorf("feed count after rejected creates = %d, want 0", count)
	}
}

func TestDiscoverAndOPMLDelegation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	discovered := []model.DiscoveredFeed{
		{URL: "https://example.com/feed.xml", Title: "Example", Type: "rss"},
		{URL: "https://example.com/atom.xml", Title: "Atom", Type: "atom"},
	}
	discoverer := &fakeDiscoverer{feeds: discovered}
	codec := &fakeOPMLCodec{importCount: 2, exported: "<opml>out</opml>"}
	svc := service.NewFeedService(pool, discoverer, nil, codec)

	got, err := svc.DiscoverFeeds(ctx, "https://example.com")
	if err != nil {
		t.Fatalf("DiscoverFeeds: %v", err)
	}
	if discoverer.calls != 1 || discoverer.url != "https://example.com" {
		t.Errorf("discoverer calls = %d, url = %q, want 1 call for https://example.com", discoverer.calls, discoverer.url)
	}
	if len(got) != len(discovered) {
		t.Fatalf("DiscoverFeeds returned %d feeds, want %d", len(got), len(discovered))
	}
	for i, want := range discovered {
		if got[i] != want {
			t.Errorf("discovered[%d] = %+v, want %+v", i, got[i], want)
		}
	}

	if _, err := svc.DiscoverFeeds(ctx, "   "); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("DiscoverFeeds blank URL error = %v, want ErrInvalidInput", err)
	}
	if discoverer.calls != 1 {
		t.Errorf("discoverer calls after blank URL = %d, want 1", discoverer.calls)
	}

	noDiscoverer := service.NewFeedService(pool, nil, nil, codec)
	if _, err := noDiscoverer.DiscoverFeeds(ctx, "https://example.com"); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("DiscoverFeeds with nil discoverer error = %v, want ErrInvalidInput", err)
	}

	discoverer.err = errors.New("discovery failed")
	if _, err := svc.DiscoverFeeds(ctx, "https://example.com"); !errors.Is(err, discoverer.err) {
		t.Errorf("DiscoverFeeds discoverer error = %v, want it to wrap %v", err, discoverer.err)
	}

	count, err := svc.ImportOPML(ctx, strings.NewReader("<opml>in</opml>"))
	if err != nil {
		t.Fatalf("ImportOPML: %v", err)
	}
	if count != codec.importCount {
		t.Errorf("ImportOPML count = %d, want %d", count, codec.importCount)
	}
	if codec.importCalls != 1 || codec.imported != "<opml>in</opml>" {
		t.Errorf("codec import calls = %d, body = %q, want 1 call with <opml>in</opml>", codec.importCalls, codec.imported)
	}

	var exported bytes.Buffer
	if err := svc.ExportOPML(ctx, &exported); err != nil {
		t.Fatalf("ExportOPML: %v", err)
	}
	if codec.exportCalls != 1 || exported.String() != codec.exported {
		t.Errorf("codec export calls = %d, stream = %q, want 1 call writing %q", codec.exportCalls, exported.String(), codec.exported)
	}

	noCodec := service.NewFeedService(pool, discoverer, nil, nil)
	if _, err := noCodec.ImportOPML(ctx, strings.NewReader("x")); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("ImportOPML with nil codec error = %v, want ErrInvalidInput", err)
	}
	if err := noCodec.ExportOPML(ctx, io.Discard); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("ExportOPML with nil codec error = %v, want ErrInvalidInput", err)
	}
}
