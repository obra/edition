package db_test

import (
	"math"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
)

// These tests run on whichever backend EDITION_TEST_DATABASE_URL selects, so
// running the suite on both proves each Dialect helper means the same thing.

func TestDialectArrayHelpers(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := db.NewTestPool(t)
	d := database.Dialect()

	feedID := insertFeed(t, ctx, database)
	var ids []int64
	for i, links := range [][]string{{"https://a", "https://b"}, {"https://c"}, nil} {
		id := queryRow(t, ctx, database, `
			INSERT INTO articles (feed_id, guid, url, title, published_at, linked_urls)
			VALUES ($1, $2, 'https://example.com', 't', now(), $3)
			RETURNING id`, feedID, string(rune('a'+i)), nonNil(links))
		ids = append(ids, id)
	}

	var links []string
	if err := database.QueryRow(ctx, `SELECT linked_urls FROM articles WHERE id = $1`, ids[0]).Scan(&links); err != nil {
		t.Fatalf("scan linked_urls: %v", err)
	}
	if len(links) != 2 || links[1] != "https://b" {
		t.Fatalf("linked_urls = %v", links)
	}

	count := func(where string, arg any) int {
		t.Helper()
		var n int
		if err := database.QueryRow(ctx, `SELECT count(*) FROM articles WHERE `+where, arg).Scan(&n); err != nil {
			t.Fatalf("count where %s: %v", where, err)
		}
		return n
	}
	if n := count(d.InArray("id", "$1"), []int64{ids[0], ids[2], 999}); n != 2 {
		t.Errorf("InArray matched %d, want 2", n)
	}
	if n := count(d.NotInArray("id", "$1"), []int64{ids[0]}); n != 2 {
		t.Errorf("NotInArray matched %d, want 2", n)
	}
	if n := count(d.InArray("url", "$1"), []string{"https://example.com"}); n != 3 {
		t.Errorf("InArray over text matched %d, want 3", n)
	}
	if n := count(d.InArray("id", "$1"), []int64{}); n != 0 {
		t.Errorf("InArray over an empty array matched %d, want 0", n)
	}
	if n := count(d.ArrayOverlaps("linked_urls", "$1"), []string{"https://b", "https://z"}); n != 1 {
		t.Errorf("ArrayOverlaps matched %d, want 1", n)
	}

	var total int
	if err := database.QueryRow(ctx,
		`SELECT count(*) FROM `+d.ArrayElements(d.Cast("$1", "bigint[]"))+` WHERE value > 1`, []int64{1, 2, 3}).Scan(&total); err != nil {
		t.Fatalf("ArrayElements: %v", err)
	}
	if total != 2 {
		t.Errorf("ArrayElements yielded %d values > 1, want 2", total)
	}
}

func TestDialectTimeVectorAndSearchHelpers(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := db.NewTestPool(t)
	d := database.Dialect()

	articleID := insertArticle(t, ctx, database)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := database.Exec(ctx, `UPDATE articles SET published_at = $1 WHERE id = $2`, base, articleID); err != nil {
		t.Fatalf("set published_at: %v", err)
	}
	var shifted time.Time
	var epoch float64
	if err := database.QueryRow(ctx,
		`SELECT `+d.AddSeconds("published_at", "$1")+`, `+d.EpochSeconds("published_at")+` FROM articles`,
		60.0).Scan(&shifted, &epoch); err != nil {
		t.Fatalf("time helpers: %v", err)
	}
	if !shifted.Equal(base.Add(time.Minute)) || epoch != float64(base.Unix()) {
		t.Fatalf("AddSeconds = %v, EpochSeconds = %v", shifted, epoch)
	}

	if _, err := database.Exec(ctx, `
		INSERT INTO article_embeddings (article_id, model, dims, embedding)
		VALUES ($1, 'm', 2, $2)`, articleID, db.NewVector([]float32{1, 0})); err != nil {
		t.Fatalf("insert embedding: %v", err)
	}
	var dist float64
	if err := database.QueryRow(ctx,
		`SELECT `+d.CosineDistance("embedding", "$1")+` FROM article_embeddings`,
		db.NewVector([]float32{-1, 0})).Scan(&dist); err != nil {
		t.Fatalf("CosineDistance: %v", err)
	}
	if math.Abs(dist-2) > 1e-6 {
		t.Fatalf("opposite-vector distance = %v, want 2", dist)
	}

	if _, err := database.Exec(ctx,
		`UPDATE articles SET content_text = 'pgvector ships HNSW' WHERE id = $1`, articleID); err != nil {
		t.Fatalf("update content: %v", err)
	}
	for query, want := range map[string]int{"hnsw": 1, "ships pgvector": 1, "missing": 0} {
		var n int
		if err := database.QueryRow(ctx,
			`SELECT count(*) FROM articles a WHERE `+d.ArticleMatches("a", "$1"),
			d.SearchArg(query)).Scan(&n); err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		if n != want {
			t.Errorf("search %q matched %d, want %d", query, n, want)
		}
	}
}

func TestDialectLockingClauseClaimsRows(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := db.NewTestPool(t)
	d := database.Dialect()

	if _, err := database.Exec(ctx, `INSERT INTO jobs (kind, payload) VALUES ('k', '{}')`); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	tx, err := database.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM jobs WHERE status = 'pending' ORDER BY id `+d.ForUpdateSkipLocked()+` LIMIT 1`).
		Scan(&id); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestConstraintHelpersOnBothBackends(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	database := db.NewTestPool(t)
	feedID := insertFeed(t, ctx, database)

	_, err := database.Exec(ctx, `INSERT INTO feeds (url, title) VALUES ('https://example.com/feed', 'dup')`)
	if !db.IsUniqueViolation(err) || db.IsForeignKeyViolation(err) {
		t.Errorf("duplicate url error = %v, want only a unique violation", err)
	}
	_, err = database.Exec(ctx, `UPDATE feeds SET category_id = 999 WHERE id = $1`, feedID)
	if !db.IsForeignKeyViolation(err) || db.IsUniqueViolation(err) {
		t.Errorf("unknown category error = %v, want only a foreign-key violation", err)
	}
	if db.IsUniqueViolation(nil) {
		t.Error("IsUniqueViolation(nil) = true")
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
