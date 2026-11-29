package db_test

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"github.com/obra/edition/internal/db"
)

// testDSN returns a connection string for the configured test backend. On
// SQLite it names a fresh file in the test's temporary directory.
func testDSN(t *testing.T) string {
	if db.TestDialect() == db.SQLite {
		return "sqlite:" + filepath.Join(t.TempDir(), "open_test.db")
	}
	return db.TestDatabaseURL()
}

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

func queryRow(t *testing.T, ctx context.Context, pool db.DB, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return id
}

func currentSchema(t *testing.T, ctx context.Context, pool db.DB) string {
	t.Helper()
	var schema string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatalf("current_schema(): %v", err)
	}
	return schema
}

func TestOpenConnects(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()

	pool, err := db.Open(ctx, testDSN(t))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping: %v", err)
	}
}

func TestOpenRejectsInvalidDSN(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()

	pool, err := db.Open(ctx, "://not-a-valid-dsn")
	if err == nil {
		pool.Close()
		t.Fatal("db.Open accepted an invalid DSN")
	}
}

func TestNewTestPoolUsesIsolatedSchemas(t *testing.T) {
	db.SkipUnlessPostgres(t)
	ctx, cancel := testContext(t)
	defer cancel()

	poolA := db.NewTestPool(t)
	poolB := db.NewTestPool(t)

	schemaA := currentSchema(t, ctx, poolA)
	schemaB := currentSchema(t, ctx, poolB)

	if !strings.HasPrefix(schemaA, "test_") {
		t.Fatalf("schema A = %q, want a test_<hex> schema", schemaA)
	}
	if !strings.HasPrefix(schemaB, "test_") {
		t.Fatalf("schema B = %q, want a test_<hex> schema", schemaB)
	}
	if schemaA == schemaB {
		t.Fatalf("both pools use schema %q; test pools must be isolated", schemaA)
	}

	if _, err := poolA.Exec(ctx, `INSERT INTO feeds (url, title) VALUES ('https://a.example/feed', 'A')`); err != nil {
		t.Fatalf("insert feed in schema A: %v", err)
	}

	var count int
	if err := poolB.QueryRow(ctx, `SELECT count(*) FROM feeds`).Scan(&count); err != nil {
		t.Fatalf("count feeds in schema B: %v", err)
	}
	if count != 0 {
		t.Fatalf("schema B sees %d feeds inserted into schema A, want 0", count)
	}
}

func TestMigrateSchemaAndVariableDimVectors(t *testing.T) {
	db.SkipUnlessPostgres(t)
	ctx, cancel := testContext(t)
	defer cancel()

	pool := db.NewTestPool(t)

	// Migrate must be idempotent: NewTestPool already ran it once.
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	schema := currentSchema(t, ctx, pool)
	if !strings.HasPrefix(schema, "test_") {
		t.Fatalf("current schema = %q, want a test_<hex> schema", schema)
	}

	migRows, migErr := pool.Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if migErr != nil {
		t.Fatalf("read schema_migrations: %v", migErr)
	}
	var versions []string
	for migRows.Next() {
		var version string
		if err := migRows.Scan(&version); err != nil {
			migRows.Close()
			t.Fatalf("scan migration version: %v", err)
		}
		versions = append(versions, version)
	}
	migRows.Close()
	if err := migRows.Err(); err != nil {
		t.Fatalf("iterate migration versions: %v", err)
	}
	wantVersions := []string{"001_init.sql", "002_custom_topics.sql"}
	if len(versions) != len(wantVersions) || versions[0] != wantVersions[0] || versions[1] != wantVersions[1] {
		t.Fatalf("applied migrations = %v, want %v", versions, wantVersions)
	}

	tables := []string{
		"categories", "feeds", "articles", "article_embeddings",
		"story_clusters", "story_cluster_articles", "topics", "article_topics",
		"feedback", "article_scores", "jobs",
	}
	for _, table := range tables {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = current_schema() AND table_name = $1
			)`, table).Scan(&exists)
		if err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table %s missing from %s schema", table, schema)
		}
	}

	feedID := queryRow(t, ctx, pool, `
		INSERT INTO feeds (kind, url, title)
		VALUES ('rss', 'https://example.com/feed.xml', 'Example Feed')
		RETURNING id`)

	articleID := queryRow(t, ctx, pool, `
		INSERT INTO articles (feed_id, guid, url, title, content_text, extracted_text, published_at)
		VALUES ($1, 'guid-1', 'https://example.com/article', 'Postgres 18 arrives',
		        'pgvector ships HNSW by default', 'readability extraction body',
		        '2026-11-27T12:00:00Z')
		RETURNING id`, feedID)

	var extractionStatus string
	var linkedURLs []string
	if err := pool.QueryRow(ctx, `SELECT extraction_status, linked_urls FROM articles WHERE id = $1`, articleID).
		Scan(&extractionStatus, &linkedURLs); err != nil {
		t.Fatalf("read article defaults: %v", err)
	}
	if extractionStatus != "none" {
		t.Errorf("extraction_status = %q, want none", extractionStatus)
	}
	if len(linkedURLs) != 0 {
		t.Errorf("linked_urls = %v, want empty", linkedURLs)
	}

	embedding1024 := make([]float32, 1024)
	embedding1024[0] = 1
	embedding768 := make([]float32, 768)
	embedding768[0] = 1

	if _, err := pool.Exec(ctx, `
		INSERT INTO article_embeddings (article_id, model, dims, embedding)
		VALUES ($1, 'emb-qwen3', 1024, $2), ($1, 'emb-nomic-moe', 768, $3)`,
		articleID, db.NewVector(embedding1024), db.NewVector(embedding768)); err != nil {
		t.Fatalf("insert 1024d and 768d embeddings for one article: %v", err)
	}

	query1024 := make([]float32, 1024)
	query1024[0] = 0.6
	query1024[1] = 0.8
	var similarity1024 float64
	if err := pool.QueryRow(ctx, `
		SELECT 1 - (embedding::vector(1024) <=> $1::vector(1024))
		FROM article_embeddings
		WHERE article_id = $2 AND model = 'emb-qwen3'`,
		db.NewVector(query1024), articleID).Scan(&similarity1024); err != nil {
		t.Fatalf("cosine similarity over embedding::vector(1024): %v", err)
	}
	if math.Abs(similarity1024-0.6) > 1e-4 {
		t.Errorf("1024d cosine similarity = %v, want 0.6", similarity1024)
	}

	var nearestModel string
	if err := pool.QueryRow(ctx, `
		SELECT model
		FROM article_embeddings
		WHERE dims = 1024
		ORDER BY embedding::vector(1024) <=> $1::vector(1024)
		LIMIT 1`, db.NewVector(query1024)).Scan(&nearestModel); err != nil {
		t.Fatalf("nearest-neighbour query over dims = 1024: %v", err)
	}
	if nearestModel != "emb-qwen3" {
		t.Errorf("nearest model = %q, want emb-qwen3", nearestModel)
	}

	query768 := make([]float32, 768)
	query768[0] = -1
	var distance768 float64
	if err := pool.QueryRow(ctx, `
		SELECT embedding::vector(768) <=> $1::vector(768)
		FROM article_embeddings
		WHERE article_id = $2 AND model = 'emb-nomic-moe'`,
		db.NewVector(query768), articleID).Scan(&distance768); err != nil {
		t.Fatalf("cosine distance over embedding::vector(768): %v", err)
	}
	if math.Abs(distance768-2) > 1e-4 {
		t.Errorf("768d cosine distance = %v, want 2 (opposite vectors)", distance768)
	}

	expectedIndexes := []string{
		"idx_articles_unread_published",
		"idx_articles_unread_fetched",
		"idx_articles_state_updated",
		"idx_articles_feed_unread_published",
		"idx_articles_saved",
		"idx_articles_canonical_url",
		"idx_articles_linked_urls",
		"idx_articles_search_tsv",
		"idx_article_embeddings_hnsw_768",
		"idx_article_embeddings_hnsw_1024",
		"idx_article_embeddings_hnsw_3584",
		"idx_story_clusters_last_published",
		"idx_story_clusters_centroid_hnsw_768",
		"idx_story_clusters_centroid_hnsw_1024",
		"idx_story_clusters_centroid_hnsw_3584",
		"idx_article_topics_topic",
	}
	rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = current_schema()`)
	if err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	indexes := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan index name: %v", err)
		}
		indexes[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate indexes: %v", err)
	}
	for _, name := range expectedIndexes {
		if !indexes[name] {
			t.Errorf("index %s missing from %s schema", name, schema)
		}
	}

	var indexDef string
	if err := pool.QueryRow(ctx, `
		SELECT indexdef FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = 'idx_article_embeddings_hnsw_3584'`).
		Scan(&indexDef); err != nil {
		t.Fatalf("read 3584d index definition: %v", err)
	}
	if !strings.Contains(indexDef, "halfvec(3584)") || !strings.Contains(indexDef, "halfvec_cosine_ops") {
		t.Errorf("3584d index definition = %q, want halfvec(3584) with halfvec_cosine_ops", indexDef)
	}
	if err := pool.QueryRow(ctx, `
		SELECT indexdef FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = 'idx_article_embeddings_hnsw_1024'`).
		Scan(&indexDef); err != nil {
		t.Fatalf("read 1024d index definition: %v", err)
	}
	if !strings.Contains(indexDef, "vector(1024)") || !strings.Contains(indexDef, "vector_cosine_ops") {
		t.Errorf("1024d index definition = %q, want vector(1024) with vector_cosine_ops", indexDef)
	}

	var titleHit, contentHit, extractedHit bool
	if err := pool.QueryRow(ctx, `
		SELECT search_tsv @@ plainto_tsquery('english', 'arrives'),
		       search_tsv @@ plainto_tsquery('english', 'HNSW'),
		       search_tsv @@ plainto_tsquery('english', 'readability')
		FROM articles WHERE id = $1`, articleID).Scan(&titleHit, &contentHit, &extractedHit); err != nil {
		t.Fatalf("query search_tsv: %v", err)
	}
	if !titleHit {
		t.Error("search_tsv does not index the title")
	}
	if !contentHit {
		t.Error("search_tsv does not index content_text")
	}
	if !extractedHit {
		t.Error("search_tsv does not index extracted_text")
	}

	if _, err := pool.Exec(ctx, `UPDATE articles SET extracted_text = 'hydration words' WHERE id = $1`, articleID); err != nil {
		t.Fatalf("update extracted_text: %v", err)
	}
	var hydrationHit bool
	if err := pool.QueryRow(ctx, `
		SELECT search_tsv @@ plainto_tsquery('english', 'hydration')
		FROM articles WHERE id = $1`, articleID).Scan(&hydrationHit); err != nil {
		t.Fatalf("query regenerated search_tsv: %v", err)
	}
	if !hydrationHit {
		t.Error("search_tsv did not regenerate after updating extracted_text")
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO feedback (target_type, target_id, value) VALUES ('article', $1, 1)`, articleID); err != nil {
		t.Fatalf("insert valid feedback: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO feedback (target_type, target_id, value) VALUES ('article', $1, 0)`, articleID); err == nil {
		t.Error("feedback accepted value 0, want CHECK violation")
	} else if !strings.Contains(err.Error(), "feedback_value_check") {
		t.Errorf("feedback value error = %q, want it to name feedback_value_check", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO feedback (target_type, target_id, value) VALUES ('bogus', 1, 1)`); err == nil {
		t.Error("feedback accepted target_type bogus, want CHECK violation")
	} else if !strings.Contains(err.Error(), "feedback_target_type_check") {
		t.Errorf("feedback target_type error = %q, want it to name feedback_target_type_check", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO feedback (target_type, target_id, value) VALUES ('article', $1, -1)`, articleID); err == nil {
		t.Error("feedback accepted a duplicate (target_type, target_id), want UNIQUE violation")
	} else if !strings.Contains(err.Error(), "feedback_target_type_target_id_key") {
		t.Errorf("feedback duplicate error = %q, want it to name feedback_target_type_target_id_key", err)
	}

	// 3584d centroids must work through halfvec because pgvector's HNSW index
	// for float32 vectors is limited to 2000 dimensions.
	centroid := make([]float32, 3584)
	centroid[0] = 1
	clusterID := queryRow(t, ctx, pool, `
		INSERT INTO story_clusters (headline, embedding_model, centroid_dims, centroid, first_published_at, last_published_at)
		VALUES ('Cluster headline', 'emb-nomic-code', 3584, $1, now(), now())
		RETURNING id`, db.NewVector(centroid))

	orthogonal := make([]float32, 3584)
	orthogonal[1] = 1
	var distance3584 float64
	if err := pool.QueryRow(ctx, `
		SELECT centroid::halfvec(3584) <=> $1::halfvec(3584)
		FROM story_clusters WHERE id = $2`,
		pgvector.NewHalfVector(orthogonal), clusterID).Scan(&distance3584); err != nil {
		t.Fatalf("cosine distance over centroid::halfvec(3584): %v", err)
	}
	if math.Abs(distance3584-1) > 1e-2 {
		t.Errorf("3584d halfvec cosine distance = %v, want 1", distance3584)
	}
}
