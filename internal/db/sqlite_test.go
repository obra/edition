package db_test

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
)

// These tests always run on SQLite, whichever backend the rest of the suite
// targets, so the adapter's conversions stay covered in a default run.

func openSQLite(t *testing.T) db.DB {
	t.Helper()
	ctx, cancel := testContext(t)
	defer cancel()
	database, err := db.Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "edition.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(database.Close)
	if err := db.Migrate(ctx, database); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	return database
}

func TestSQLitePathParsesURLs(t *testing.T) {
	cases := map[string]string{
		"sqlite:edition.db":            "edition.db",
		"sqlite:./data/edition.db":     "./data/edition.db",
		"sqlite:///var/lib/edition.db": "/var/lib/edition.db",
		"sqlite://edition.db":          "edition.db",
	}
	for url, want := range cases {
		got, ok := db.SQLitePath(url)
		if !ok || got != want {
			t.Errorf("SQLitePath(%q) = %q, %v; want %q, true", url, got, ok, want)
		}
	}
	if _, ok := db.SQLitePath("postgres://localhost/edition"); ok {
		t.Error("SQLitePath accepted a postgres URL")
	}
}

func TestOpenSQLiteRejectsMemoryAndEmptyPaths(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	for _, url := range []string{"sqlite:", "sqlite::memory:"} {
		if database, err := db.Open(ctx, url); err == nil {
			database.Close()
			t.Errorf("Open(%q) succeeded, want an error", url)
		}
	}
}

func TestSQLiteMigrateIsIdempotentAndRecordsVersions(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)
	if database.Dialect() != db.SQLite {
		t.Fatalf("Dialect() = %v, want sqlite", database.Dialect())
	}
	if err := db.Migrate(ctx, database); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var versions string
	if err := database.QueryRow(ctx,
		`SELECT string_agg(version, ',' ORDER BY version) FROM schema_migrations`).Scan(&versions); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if versions != "001_init.sql,002_custom_topics.sql" {
		t.Fatalf("applied migrations = %q", versions)
	}
	var source, prompt string
	if err := database.QueryRow(ctx, `
		INSERT INTO topics (slug, name, description) VALUES ('s', 'n', 'd')
		RETURNING source, prompt`).Scan(&source, &prompt); err != nil {
		t.Fatalf("insert topic: %v", err)
	}
	if source != "auto" || prompt != "" {
		t.Fatalf("topic defaults = %q, %q; want auto and empty", source, prompt)
	}
}

func TestSQLiteTimestampsRoundTripAndSortAsText(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)

	feedID := insertFeed(t, ctx, database)
	// A non-UTC zone and nanoseconds must come back as the same instant,
	// rounded to microseconds like Postgres.
	zone := time.FixedZone("CST", -6*3600)
	early := time.Date(2026, 11, 27, 6, 0, 0, 123456789, zone)
	late := early.Add(90 * time.Minute)

	for i, published := range []time.Time{late, early} {
		if _, err := database.Exec(ctx, `
			INSERT INTO articles (feed_id, guid, url, title, published_at)
			VALUES ($1, $2, 'https://example.com', 't', $3)`,
			feedID, string(rune('a'+i)), published); err != nil {
			t.Fatalf("insert article: %v", err)
		}
	}

	rows, err := database.Query(ctx, `SELECT published_at, fetched_at FROM articles ORDER BY published_at`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got []time.Time
	for rows.Next() {
		var published, fetched time.Time
		if err := rows.Scan(&published, &fetched); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if time.Since(fetched) > time.Minute || time.Since(fetched) < -time.Minute {
			t.Errorf("fetched_at default = %v, want about now", fetched)
		}
		got = append(got, published)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(got) != 2 || !got[0].Equal(early.Round(time.Microsecond)) || !got[1].Equal(late.Round(time.Microsecond)) {
		t.Fatalf("published_at order = %v, want %v then %v", got, early, late)
	}

	// Comparing a column with a time argument and with now() must use time
	// order, and a column default must compare cleanly with now().
	var before, total int
	if err := database.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE published_at < $1), count(*) FILTER (WHERE fetched_at <= now())
		FROM articles`, early.Add(time.Minute)).Scan(&before, &total); err != nil {
		t.Fatalf("compare times: %v", err)
	}
	if before != 1 || total != 2 {
		t.Fatalf("before = %d, fetched <= now() = %d; want 1 and 2", before, total)
	}

	var readAt *time.Time
	if err := database.QueryRow(ctx, `SELECT read_at FROM articles LIMIT 1`).Scan(&readAt); err != nil {
		t.Fatalf("scan NULL into **time.Time: %v", err)
	}
	if readAt != nil {
		t.Fatalf("read_at = %v, want nil", readAt)
	}
}

func TestSQLiteVectorsAndCosineDistance(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)
	articleID := insertArticle(t, ctx, database)

	stored := []float32{1, 0, 0.5}
	if _, err := database.Exec(ctx, `
		INSERT INTO article_embeddings (article_id, model, dims, embedding)
		VALUES ($1, 'm', 3, $2)`, articleID, db.NewVector(stored)); err != nil {
		t.Fatalf("insert embedding: %v", err)
	}

	var back db.Vector
	var dist float64
	query := db.NewVector([]float32{0, 1, 0})
	if err := database.QueryRow(ctx, `
		SELECT embedding, `+db.SQLite.CosineDistance("embedding", "$1")+`
		FROM article_embeddings`, query).Scan(&back, &dist); err != nil {
		t.Fatalf("select embedding: %v", err)
	}
	if got := back.Slice(); len(got) != 3 || got[0] != 1 || got[2] != 0.5 {
		t.Fatalf("embedding round trip = %v, want %v", got, stored)
	}
	if math.Abs(dist-1) > 1e-6 {
		t.Fatalf("orthogonal cosine distance = %v, want 1", dist)
	}

	// A zero vector has no direction: it must sort after real matches and
	// never pass a similarity floor, like pgvector's NaN.
	var zeroDist float64
	if err := database.QueryRow(ctx, `SELECT `+db.SQLite.CosineDistance("embedding", "$1")+` FROM article_embeddings`,
		db.NewVector([]float32{0, 0, 0})).Scan(&zeroDist); err != nil {
		t.Fatalf("zero-vector distance: %v", err)
	}
	if !math.IsInf(zeroDist, 1) {
		t.Fatalf("zero-vector distance = %v, want +Inf", zeroDist)
	}
}

func TestSQLiteFunctionsMatchPostgres(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)

	var greatest, least int64
	var allNull *int64
	if err := database.QueryRow(ctx, `SELECT greatest(1, NULL, 3), least(NULL, 4, 2), greatest(NULL, NULL)`).
		Scan(&greatest, &least, &allNull); err != nil {
		t.Fatalf("greatest/least: %v", err)
	}
	if greatest != 3 || least != 2 || allNull != nil {
		t.Fatalf("greatest = %d, least = %d, all-NULL = %v; want 3, 2, nil", greatest, least, allNull)
	}

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var shifted time.Time
	var epoch float64
	if err := database.QueryRow(ctx, `SELECT `+db.SQLite.AddSeconds("$1", "90.5")+`, `+db.SQLite.EpochSeconds("$1"),
		base).Scan(&shifted, &epoch); err != nil {
		t.Fatalf("add_seconds/epoch_seconds: %v", err)
	}
	if want := base.Add(90*time.Second + 500*time.Millisecond); !shifted.Equal(want) {
		t.Fatalf("add_seconds = %v, want %v", shifted, want)
	}
	if epoch != float64(base.Unix()) {
		t.Fatalf("epoch_seconds = %v, want %v", epoch, base.Unix())
	}
}

func TestSQLiteFullTextSearchTracksArticleText(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)
	articleID := insertArticle(t, ctx, database)

	count := func(query string) int {
		t.Helper()
		var n int
		if err := database.QueryRow(ctx,
			`SELECT count(*) FROM articles a WHERE `+db.SQLite.ArticleMatches("a", "$1"),
			db.SQLite.SearchArg(query)).Scan(&n); err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		return n
	}

	if _, err := database.Exec(ctx,
		`UPDATE articles SET title = 'Reactors arriving', extracted_text = 'readability body' WHERE id = $1`,
		articleID); err != nil {
		t.Fatalf("update article: %v", err)
	}
	if count("reactor") != 1 {
		t.Error("stemmed title term did not match")
	}
	if count(`body: readability!`) != 1 {
		t.Error("query with FTS5 punctuation did not match as plain words")
	}
	if count("original") != 0 {
		t.Error("old title still matches after update")
	}
	if count("!!!") != 0 {
		t.Error("query with no words matched")
	}
	// websearch_to_tsquery operators: -word excludes, or alternates, and
	// quotes make a phrase.
	if count("reactor -readability") != 0 {
		t.Error("-word did not exclude a matching article")
	}
	if count("reactor -banana") != 1 {
		t.Error("-word excluded an article without that word")
	}
	if count("banana or readability") != 1 {
		t.Error("or did not alternate")
	}
	if count(`"readability body"`) != 1 || count(`"body readability"`) != 0 {
		t.Error("quoted text did not search as a phrase")
	}
	if _, err := database.Exec(ctx, `DELETE FROM articles WHERE id = $1`, articleID); err != nil {
		t.Fatalf("delete article: %v", err)
	}
	if count("reactor") != 0 {
		t.Error("deleted article still matches")
	}
}

func TestSQLiteConstraintsAndErrors(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)
	feedID := insertFeed(t, ctx, database)

	_, err := database.Exec(ctx, `INSERT INTO feeds (url, title) VALUES ('https://example.com/feed', 'dup')`)
	if !db.IsUniqueViolation(err) {
		t.Errorf("duplicate feed url error = %v, want a unique violation", err)
	}

	// RETURNING surfaces a constraint failure through Scan.
	var id int64
	err = database.QueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES ('https://example.com/feed', 'dup') RETURNING id`).Scan(&id)
	if !db.IsUniqueViolation(err) {
		t.Errorf("duplicate feed url via RETURNING error = %v, want a unique violation", err)
	}

	_, err = database.Exec(ctx, `UPDATE feeds SET category_id = 999 WHERE id = $1`, feedID)
	if !db.IsForeignKeyViolation(err) {
		t.Errorf("unknown category error = %v, want a foreign-key violation", err)
	}

	_, err = database.Exec(ctx, `INSERT INTO feedback (target_type, target_id, value) VALUES ('article', 1, 0)`)
	if err == nil || !strings.Contains(err.Error(), "feedback_value_check") {
		t.Errorf("feedback value 0 error = %v, want feedback_value_check", err)
	}

	err = database.QueryRow(ctx, `SELECT id FROM feeds WHERE id = -1`).Scan(&id)
	if !errors.Is(err, db.ErrNoRows) {
		t.Errorf("missing row error = %v, want ErrNoRows", err)
	}

	articleID := insertArticleForFeed(t, ctx, database, feedID, "cascade")
	if _, err := database.Exec(ctx, `DELETE FROM feeds WHERE id = $1`, feedID); err != nil {
		t.Fatalf("delete feed: %v", err)
	}
	var left int
	if err := database.QueryRow(ctx, `SELECT count(*) FROM articles WHERE id = $1`, articleID).Scan(&left); err != nil {
		t.Fatalf("count articles: %v", err)
	}
	if left != 0 {
		t.Error("deleting a feed did not cascade to its articles; foreign keys are off")
	}
}

func TestSQLiteTransactionsCommitAndRollBack(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := openSQLite(t)

	tx, err := database.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO categories (name) VALUES ('rolled back')`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	tx, err = database.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO categories (name) VALUES ('kept')`); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback after commit = %v, want nil", err)
	}

	var names string
	if err := database.QueryRow(ctx, `SELECT string_agg(name, ',') FROM categories`).Scan(&names); err != nil {
		t.Fatalf("read categories: %v", err)
	}
	if names != "kept" {
		t.Fatalf("categories = %q, want kept", names)
	}
}

func insertFeed(t *testing.T, ctx context.Context, database db.DB) int64 {
	t.Helper()
	return queryRow(t, ctx, database,
		`INSERT INTO feeds (url, title) VALUES ('https://example.com/feed', 'Feed') RETURNING id`)
}

func insertArticle(t *testing.T, ctx context.Context, database db.DB) int64 {
	t.Helper()
	return insertArticleForFeed(t, ctx, database, insertFeed(t, ctx, database), "guid")
}

func insertArticleForFeed(t *testing.T, ctx context.Context, database db.DB, feedID int64, guid string) int64 {
	t.Helper()
	return queryRow(t, ctx, database, `
		INSERT INTO articles (feed_id, guid, url, title, published_at)
		VALUES ($1, $2, 'https://example.com/a', 'Original title', $3)
		RETURNING id`, feedID, guid, time.Now())
}

func TestSearchArgBuildsFTS5Queries(t *testing.T) {
	cases := map[string]string{
		"apple pie":            `("apple" "pie")`,
		"apple -pie":           `("apple") NOT "pie"`,
		"apple or pear -pie":   `("apple" OR "pear") NOT "pie"`,
		`"big apple" pie`:      `("big apple" "pie")`,
		`or apple or`:          `("apple")`,
		`-pie`:                 `""`,
		`!!! "" -`:             `""`,
		`AT&T's "OR" (fts5*)`:  `("AT" "T" "s" "OR" "fts5")`,
		`"unterminated phrase`: `("unterminated phrase")`,
	}
	for in, want := range cases {
		if got := db.SQLite.SearchArg(in); got != want {
			t.Errorf("SearchArg(%q) = %s, want %s", in, got, want)
		}
	}
	if got := db.Postgres.SearchArg("apple -pie"); got != "apple -pie" {
		t.Errorf("Postgres SearchArg changed the query: %q", got)
	}
}
