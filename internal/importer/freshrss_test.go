package importer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/obra/edition/internal/db"
)

type recordedJob struct {
	kind      string
	dedupeKey string
	payload   any
}

type recordingEnqueuer struct {
	jobs []recordedJob
}

func (r *recordingEnqueuer) Enqueue(_ context.Context, kind, dedupeKey string, payload any) error {
	r.jobs = append(r.jobs, recordedJob{kind: kind, dedupeKey: dedupeKey, payload: payload})
	return nil
}

type freshrssFixture struct {
	path     string
	qaAt     time.Time
	oldAt    time.Time
	recentAt time.Time
}

// newFreshRSSFixture writes a minimal FreshRSS snapshot with the columns the
// importer reads and returns its path. The writer is closed before returning so
// the importer can open the file read-only.
func newFreshRSSFixture(t *testing.T) freshrssFixture {
	t.Helper()

	fixture := freshrssFixture{
		path:     filepath.Join(t.TempDir(), "freshrss.sqlite"),
		qaAt:     time.Now().Add(-2 * time.Hour).Truncate(time.Second),
		oldAt:    time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC),
		recentAt: time.Now().Add(-30 * time.Minute).Truncate(time.Second),
	}
	normalAt := time.Now().Add(-time.Hour).Truncate(time.Second)

	writer, err := sql.Open("sqlite", fixture.path)
	if err != nil {
		t.Fatalf("open freshrss fixture: %v", err)
	}

	schema := []string{
		`CREATE TABLE category (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE feed (id INTEGER PRIMARY KEY, url TEXT NOT NULL, category INTEGER,
			name TEXT NOT NULL, website TEXT, description TEXT,
			lastUpdate INTEGER, error TEXT, ttl INTEGER)`,
		`CREATE TABLE entry (id INTEGER PRIMARY KEY, guid TEXT, title TEXT, author TEXT,
			content TEXT, link TEXT, date INTEGER, lastSeen INTEGER,
			is_read INTEGER DEFAULT 0, is_favorite INTEGER DEFAULT 0,
			id_feed INTEGER, tags TEXT, UNIQUE (id_feed, guid))`,
	}
	for _, statement := range schema {
		if _, err := writer.Exec(statement); err != nil {
			t.Fatalf("create freshrss fixture schema: %v", err)
		}
	}

	if _, err := writer.Exec(`INSERT INTO category (id, name) VALUES (1, 'Tech'), (2, 'Photography')`); err != nil {
		t.Fatalf("seed freshrss categories: %v", err)
	}
	if _, err := writer.Exec(`INSERT INTO feed (id, url, category, name, website, description) VALUES
		(10, 'https://example.com/feed.xml', 1, 'Example Feed', 'https://example.com', NULL),
		(20, 'https://photos.example.com/rss', 2, 'Photo Feed', NULL, NULL)`); err != nil {
		t.Fatalf("seed freshrss feeds: %v", err)
	}

	normalBody := "<p>" + strings.Repeat(
		"This is a reasonably long article body used to make the hydration threshold check pass. ", 8,
	) + "</p><script>alert(1)</script>"

	entries := []struct {
		id         int64
		guid       any
		title      string
		author     any
		content    any
		link       string
		date       int64
		lastSeen   int64
		isRead     int64
		isFavorite int64
		idFeed     int64
	}{
		{100, "guid-normal", "Normal Post", "Jane Doe", normalBody,
			"https://example.com/normal?utm_source=feed&fbclid=abc",
			normalAt.Unix(), normalAt.Unix(), 0, 0, 10},
		{101, "guid-qa", "Q&amp;A &amp; deals", nil, nil,
			"https://example.com/qa", 0, fixture.qaAt.Unix(), 1, 1, 10},
		{102, nil, "Old Post", nil, "<p>old short</p>",
			"https://photos.example.com/old", fixture.oldAt.Unix(), fixture.oldAt.Unix(), 0, 0, 20},
		{103, "guid-recent", "Recent Short", "Sam", "<p>tiny</p>",
			"https://photos.example.com/recent", fixture.recentAt.Unix(), fixture.recentAt.Unix(), 0, 0, 20},
	}
	for _, entry := range entries {
		if _, err := writer.Exec(`
			INSERT INTO entry (id, guid, title, author, content, link, date, lastSeen,
				is_read, is_favorite, id_feed)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			entry.id, entry.guid, entry.title, entry.author, entry.content, entry.link,
			entry.date, entry.lastSeen, entry.isRead, entry.isFavorite, entry.idFeed,
		); err != nil {
			t.Fatalf("seed freshrss entry %d: %v", entry.id, err)
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("close freshrss fixture: %v", err)
	}
	return fixture
}

type articleRecord struct {
	ID           int64
	GUID         string
	Title        string
	URL          string
	CanonicalURL sql.NullString
	ContentHTML  sql.NullString
	ContentText  sql.NullString
	Author       sql.NullString
	PublishedAt  time.Time
	IsRead       bool
	ReadAt       sql.NullTime
	IsSaved      bool
	SavedAt      sql.NullTime
}

func readArticle(t *testing.T, ctx context.Context, pool db.DB, id int64) articleRecord {
	t.Helper()

	var article articleRecord
	err := pool.QueryRow(ctx, `
		SELECT id, guid, title, url, canonical_url, content_html, content_text, author,
			published_at, is_read, read_at, is_saved, saved_at
		FROM articles WHERE id = $1`, id,
	).Scan(
		&article.ID, &article.GUID, &article.Title, &article.URL, &article.CanonicalURL,
		&article.ContentHTML, &article.ContentText, &article.Author, &article.PublishedAt,
		&article.IsRead, &article.ReadAt, &article.IsSaved, &article.SavedAt,
	)
	if err != nil {
		t.Fatalf("read article %d: %v", id, err)
	}
	return article
}

func countArticles(t *testing.T, ctx context.Context, pool db.DB) int {
	t.Helper()

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM articles`).Scan(&count); err != nil {
		t.Fatalf("count articles: %v", err)
	}
	return count
}

func articleIDsByFreshRSSID(t *testing.T, ctx context.Context, pool db.DB) map[int64]int64 {
	t.Helper()

	rows, err := pool.Query(ctx, `SELECT freshrss_id, id FROM articles WHERE freshrss_id IS NOT NULL`)
	if err != nil {
		t.Fatalf("query article freshrss ids: %v", err)
	}
	defer rows.Close()

	ids := make(map[int64]int64)
	for rows.Next() {
		var freshID, articleID int64
		if err := rows.Scan(&freshID, &articleID); err != nil {
			t.Fatalf("scan article freshrss ids: %v", err)
		}
		ids[freshID] = articleID
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read article freshrss ids: %v", err)
	}
	return ids
}

func TestImportFreshRSSSchemaMappingAndIdempotency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	fixture := newFreshRSSFixture(t)
	pool := db.NewTestPool(t)
	enqueuer := &recordingEnqueuer{}
	opts := FreshRSSOptions{DBPath: fixture.path, ClusterDays: 30, BatchSize: 2}

	stats, err := ImportFreshRSS(ctx, pool, enqueuer, opts)
	if err != nil {
		t.Fatalf("ImportFreshRSS: %v", err)
	}

	wantStats := FreshRSSStats{Categories: 2, Feeds: 2, EntriesRead: 4, EntriesInserted: 4, JobsEnqueued: 3}
	if stats != wantStats {
		t.Fatalf("ImportFreshRSS stats = %+v, want %+v", stats, wantStats)
	}

	if got := countArticles(t, ctx, pool); got != 4 {
		t.Fatalf("article count after first import = %d, want 4", got)
	}

	ids := articleIDsByFreshRSSID(t, ctx, pool)
	if len(ids) != 4 {
		t.Fatalf("articles with a freshrss_id = %d, want 4", len(ids))
	}
	for freshID := int64(100); freshID <= 103; freshID++ {
		if _, ok := ids[freshID]; !ok {
			t.Fatalf("missing article for freshrss entry %d", freshID)
		}
	}

	normal := readArticle(t, ctx, pool, ids[100])
	qa := readArticle(t, ctx, pool, ids[101])
	old := readArticle(t, ctx, pool, ids[102])
	recent := readArticle(t, ctx, pool, ids[103])

	if normal.Title != "Normal Post" {
		t.Errorf("entry 100 title = %q, want %q", normal.Title, "Normal Post")
	}
	if qa.Title != "Q&A & deals" {
		t.Errorf("entry 101 title = %q, want %q", qa.Title, "Q&A & deals")
	}
	if normal.CanonicalURL.String != "https://example.com/normal" {
		t.Errorf("entry 100 canonical_url = %q, want %q", normal.CanonicalURL.String, "https://example.com/normal")
	}
	if strings.Contains(normal.ContentHTML.String, "<script") {
		t.Errorf("entry 100 content_html still contains a script tag: %q", normal.ContentHTML.String)
	}
	if old.GUID != "https://photos.example.com/old" {
		t.Errorf("entry 102 guid = %q, want its link %q", old.GUID, "https://photos.example.com/old")
	}
	if !qa.IsRead || !qa.IsSaved {
		t.Errorf("entry 101 is_read/is_saved = %v/%v, want true/true", qa.IsRead, qa.IsSaved)
	}
	if !qa.ReadAt.Valid || !qa.ReadAt.Time.Equal(qa.PublishedAt) {
		t.Errorf("entry 101 read_at = %+v, want its published_at %s", qa.ReadAt, qa.PublishedAt)
	}
	if !qa.SavedAt.Valid || !qa.SavedAt.Time.Equal(qa.PublishedAt) {
		t.Errorf("entry 101 saved_at = %+v, want its published_at %s", qa.SavedAt, qa.PublishedAt)
	}
	if diff := qa.PublishedAt.Sub(fixture.qaAt); diff > 2*time.Second || diff < -2*time.Second {
		t.Errorf("entry 101 published_at = %s, want lastSeen %s", qa.PublishedAt, fixture.qaAt)
	}
	if !old.PublishedAt.Equal(fixture.oldAt) {
		t.Errorf("entry 102 published_at = %s, want %s", old.PublishedAt, fixture.oldAt)
	}
	if !recent.PublishedAt.Equal(fixture.recentAt) {
		t.Errorf("entry 103 published_at = %s, want %s", recent.PublishedAt, fixture.recentAt)
	}
	if !normal.Author.Valid || normal.Author.String != "Jane Doe" {
		t.Errorf("entry 100 author = %+v, want %q", normal.Author, "Jane Doe")
	}
	if qa.Author.Valid {
		t.Errorf("entry 101 author = %q, want NULL", qa.Author.String)
	}
	if normal.IsRead || normal.IsSaved || normal.ReadAt.Valid || normal.SavedAt.Valid {
		t.Errorf("entry 100 read/saved state = %+v, want all false/NULL", normal)
	}

	var photoCategory string
	err = pool.QueryRow(ctx, `
		SELECT c.name
		FROM articles a
		JOIN feeds f ON f.id = a.feed_id
		JOIN categories c ON c.id = f.category_id
		WHERE a.freshrss_id = 102`,
	).Scan(&photoCategory)
	if err != nil {
		t.Fatalf("query category for entry 102's feed: %v", err)
	}
	if photoCategory != "Photography" {
		t.Errorf("entry 102 feed category = %q, want %q", photoCategory, "Photography")
	}

	if len(enqueuer.jobs) != 3 {
		t.Fatalf("first import enqueued %d jobs, want 3: %+v", len(enqueuer.jobs), enqueuer.jobs)
	}
	wantKind := map[int64]string{100: "embed", 101: "hydrate", 103: "hydrate"}
	articleFreshRSS := make(map[int64]int64, len(ids))
	for freshID, articleID := range ids {
		articleFreshRSS[articleID] = freshID
	}
	kindCounts := make(map[string]int)
	enqueued := make(map[int64]bool)
	for _, job := range enqueuer.jobs {
		payload, ok := job.payload.(map[string]int64)
		if !ok {
			t.Fatalf("job payload type = %T, want map[string]int64", job.payload)
		}
		articleID := payload["article_id"]
		freshID, ok := articleFreshRSS[articleID]
		if !ok {
			t.Fatalf("job payload article_id %d does not match an imported article", articleID)
		}
		if job.kind != wantKind[freshID] {
			t.Errorf("entry %d enqueued kind %q, want %q", freshID, job.kind, wantKind[freshID])
		}
		if want := fmt.Sprintf("%s:%d", job.kind, articleID); job.dedupeKey != want {
			t.Errorf("entry %d dedupe key = %q, want %q", freshID, job.dedupeKey, want)
		}
		kindCounts[job.kind]++
		enqueued[freshID] = true
	}
	if kindCounts["embed"] != 1 || kindCounts["hydrate"] != 2 {
		t.Errorf("job kinds = %+v, want 1 embed and 2 hydrate", kindCounts)
	}
	if len(enqueued) != 3 || enqueued[102] {
		t.Errorf("entries with jobs = %v, want 100, 101, and 103 only", enqueued)
	}

	secondEnqueuer := &recordingEnqueuer{}
	secondStats, err := ImportFreshRSS(ctx, pool, secondEnqueuer, opts)
	if err != nil {
		t.Fatalf("second ImportFreshRSS: %v", err)
	}

	wantSecondStats := FreshRSSStats{Categories: 2, Feeds: 2, EntriesRead: 4, EntriesInserted: 0, JobsEnqueued: 0}
	if secondStats != wantSecondStats {
		t.Fatalf("second ImportFreshRSS stats = %+v, want %+v", secondStats, wantSecondStats)
	}
	if got := countArticles(t, ctx, pool); got != 4 {
		t.Fatalf("article count after second import = %d, want 4", got)
	}
	if len(secondEnqueuer.jobs) != 0 {
		t.Fatalf("second import enqueued %d jobs, want 0", len(secondEnqueuer.jobs))
	}

	secondIDs := articleIDsByFreshRSSID(t, ctx, pool)
	if len(secondIDs) != 4 {
		t.Fatalf("articles with a freshrss_id after second import = %d, want 4", len(secondIDs))
	}
	for freshID, articleID := range ids {
		if secondIDs[freshID] != articleID {
			t.Errorf("entry %d article id after second import = %d, want %d", freshID, secondIDs[freshID], articleID)
		}
	}

	qaAfter := readArticle(t, ctx, pool, ids[101])
	if qaAfter.Title != "Q&A & deals" || !qaAfter.IsRead || !qaAfter.IsSaved {
		t.Errorf("entry 101 after second import = title %q read %v saved %v, want %q true true",
			qaAfter.Title, qaAfter.IsRead, qaAfter.IsSaved, "Q&A & deals")
	}
}

// TestStageRowRejectsUnsafeArticleURLs proves imported entries never carry a
// script or data link into articles.url.
func TestStageRowRejectsUnsafeArticleURLs(t *testing.T) {
	entry := freshRSSEntry{
		id:     7,
		guid:   sql.NullString{String: "unsafe", Valid: true},
		title:  sql.NullString{String: "Unsafe", Valid: true},
		link:   sql.NullString{String: "javascript:alert(1)", Valid: true},
		date:   sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
		feedID: sql.NullInt64{Int64: 1, Valid: true},
	}
	row := articleInsertRow(entry, 1, "https://example.com/feed.xml")
	entryURL := row[2].(string)
	if entryURL != "https://example.com/feed.xml" {
		t.Errorf("inserted url = %q, want the http feed URL fallback", entryURL)
	}
	canonicalURL := row[3].(string)
	if canonicalURL == "" || !strings.HasPrefix(canonicalURL, "https://") {
		t.Errorf("inserted canonical_url = %q, want the canonical feed URL", canonicalURL)
	}
}

func TestImportFreshRSSInsertsBatchesLargerThanOneChunk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	fixture := newFreshRSSFixture(t)
	// Two full insert chunks plus one more row land in one default-size batch.
	bulk := 2*articleInsertChunkRows + 1
	writer, err := sql.Open("sqlite", fixture.path)
	if err != nil {
		t.Fatalf("reopen freshrss fixture: %v", err)
	}
	if _, err := writer.Exec(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO entry (id, guid, title, content, link, date, lastSeen, id_feed)
		SELECT 1000 + i, 'bulk-' || i, 'Bulk ' || i, '<p>bulk</p>',
			'https://example.com/bulk/' || i, 1420070400, 1420070400, 10
		FROM n`, bulk); err != nil {
		t.Fatalf("seed bulk freshrss entries: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close freshrss fixture: %v", err)
	}

	pool := db.NewTestPool(t)
	opts := FreshRSSOptions{DBPath: fixture.path}
	stats, err := ImportFreshRSS(ctx, pool, nil, opts)
	if err != nil {
		t.Fatalf("ImportFreshRSS: %v", err)
	}
	if want := 4 + bulk; stats.EntriesRead != want || stats.EntriesInserted != want {
		t.Fatalf("stats = %+v, want %d entries read and inserted", stats, want)
	}
	if got := countArticles(t, ctx, pool); got != 4+bulk {
		t.Fatalf("article count = %d, want %d", got, 4+bulk)
	}

	again, err := ImportFreshRSS(ctx, pool, nil, opts)
	if err != nil {
		t.Fatalf("second ImportFreshRSS: %v", err)
	}
	if again.EntriesInserted != 0 {
		t.Errorf("second import inserted %d entries, want 0", again.EntriesInserted)
	}
}
