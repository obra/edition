package clustering

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

type evalTestEmbedder struct {
	calls int
}

var _ model.Embedder = (*evalTestEmbedder)(nil)

func (f *evalTestEmbedder) Embed(ctx context.Context, modelName string, texts []string) ([][]float32, error) {
	f.calls++
	dims := 1024
	if modelName == "emb-nomic-moe" {
		dims = 768
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vector := make([]float32, dims)
		group := 3
		switch {
		case strings.Contains(text, "group-a"):
			group = 0
		case strings.Contains(text, "group-b"):
			group = 1
		case strings.Contains(text, "group-c"):
			group = 2
		}
		vector[group] = 1
		vector[dims-1] = float32((len(text)%7)+1) / 100
		out[i] = vector
	}
	return out, nil
}

type evalTestDecider struct {
	calls int
}

var _ model.Decider = (*evalTestDecider)(nil)

func (f *evalTestDecider) Decide(ctx context.Context, modelName, state string, prompts map[string]string) (map[string]float64, error) {
	f.calls++
	scores := make(map[string]float64, len(prompts))
	for key := range prompts {
		scores[key] = 0.9
	}
	return scores, nil
}

type evalTestLLM struct {
	calls int
}

var _ model.TextGenerator = (*evalTestLLM)(nil)

func (f *evalTestLLM) GenerateJSON(ctx context.Context, modelName, instructions, input string, out any) error {
	f.calls++
	payload, err := json.Marshal(map[string]string{
		"headline":    "Synthesized headline",
		"overview_md": "## Overview\n\nA neutral summary.",
	})
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, out)
}

func TestRunClusterEvalWritesComparisonReportWithoutMutatingLiveTables(t *testing.T) {
	ctx := context.Background()
	pool := db.NewTestPool(t)

	feeds := []int64{
		evalTestSeedFeed(t, ctx, pool, "https://example.com/one.xml", "Feed One"),
		evalTestSeedFeed(t, ctx, pool, "https://example.com/two.xml", "Feed Two"),
		evalTestSeedFeed(t, ctx, pool, "https://example.com/three.xml", "Feed Three"),
	}

	now := time.Now().UTC()
	const articleCount = 12
	articleIDs := make([]int64, 0, articleCount)
	for i := 0; i < articleCount; i++ {
		group := string(rune('a' + i/4))
		published := now.Add(-time.Duration(articleCount-i) * time.Hour)
		title := fmt.Sprintf("group-%s story %d", group, i)
		content := fmt.Sprintf("group-%s body for article %d", group, i)
		articleIDs = append(articleIDs, evalTestSeedArticle(t, ctx, pool,
			feeds[i%len(feeds)], fmt.Sprintf("guid-%d", i), title, content, published))
	}

	evalTestSeedCluster(t, ctx, pool, "Seed story", 2, articleIDs[0], articleIDs[1])
	topicID := evalTestSeedTopic(t, ctx, pool, "seed-topic", "Seed topic")
	evalTestSeedArticleTopic(t, ctx, pool, articleIDs[2], topicID, 0.8)
	evalTestSeedFeedback(t, ctx, pool, "article", articleIDs[3], 1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO article_scores (article_id, affinity_score, is_dimmed)
		VALUES ($1, 0.5, false)`, articleIDs[4]); err != nil {
		t.Fatalf("seed article_scores: %v", err)
	}

	before := evalTestSnapshot(t, ctx, pool)

	embedder := &evalTestEmbedder{}
	decider := &evalTestDecider{}
	llm := &evalTestLLM{}
	outDir := t.TempDir()

	summary, err := RunClusterEval(ctx, pool, embedder, decider, llm, EvalOptions{
		Days:          7,
		EmbedModels:   []string{"emb-qwen3", "emb-nomic-moe"},
		DeciderModels: []string{"pplx-decider-v1.3", "djev"},
		LLMModel:      "deepseek-4.1-flash-background",
		OutDir:        outDir,
	})
	if err != nil {
		t.Fatalf("RunClusterEval: %v", err)
	}

	if summary.ArticleCount != articleCount {
		t.Errorf("ArticleCount = %d, want %d", summary.ArticleCount, articleCount)
	}
	if len(summary.Runs) != 4 {
		t.Fatalf("len(Runs) = %d, want 4", len(summary.Runs))
	}
	for _, run := range summary.Runs {
		if run.ArticleCount != articleCount {
			t.Errorf("run %s|%s ArticleCount = %d, want %d", run.EmbedModel, run.DeciderModel, run.ArticleCount, articleCount)
		}
		if run.ClusterCount != 3 {
			t.Errorf("run %s|%s ClusterCount = %d, want 3", run.EmbedModel, run.DeciderModel, run.ClusterCount)
		}
		if run.MultiArticleClusters != 3 {
			t.Errorf("run %s|%s MultiArticleClusters = %d, want 3", run.EmbedModel, run.DeciderModel, run.MultiArticleClusters)
		}
		if run.LargestCluster != 4 {
			t.Errorf("run %s|%s LargestCluster = %d, want 4", run.EmbedModel, run.DeciderModel, run.LargestCluster)
		}
		if len(run.Clusters) != 3 {
			t.Errorf("run %s|%s len(Clusters) = %d, want 3", run.EmbedModel, run.DeciderModel, len(run.Clusters))
		}
		if run.EmbedCalls < 0 || run.DecideCalls < 0 || run.ClusteringMs < 0 {
			t.Errorf("run %s|%s has negative counters: %+v", run.EmbedModel, run.DeciderModel, run)
		}
	}

	if len(summary.PairwiseAgreement) != 6 {
		t.Errorf("len(PairwiseAgreement) = %d, want 6 unordered run pairs", len(summary.PairwiseAgreement))
	}
	for key, agreement := range summary.PairwiseAgreement {
		if agreement < 0 || agreement > 1 {
			t.Errorf("agreement for %q = %v, want within [0, 1]", key, agreement)
		}
	}

	if len(summary.OverviewSamples) == 0 {
		t.Fatal("OverviewSamples is empty, want synthesized samples")
	}
	for _, sample := range summary.OverviewSamples {
		if sample.Err != "" {
			t.Errorf("overview sample %s|%s error: %s", sample.EmbedModel, sample.DeciderModel, sample.Err)
		}
		if sample.Headline == "" && sample.Err == "" {
			t.Errorf("overview sample %s|%s has no headline", sample.EmbedModel, sample.DeciderModel)
		}
	}
	if strings.TrimSpace(summary.TopicSummary) == "" {
		t.Error("TopicSummary is empty")
	}

	wantMD := filepath.Join(outDir, "report.md")
	wantHTML := filepath.Join(outDir, "report.html")
	if summary.ReportMDPath != wantMD {
		t.Errorf("ReportMDPath = %q, want %q", summary.ReportMDPath, wantMD)
	}
	if summary.ReportHTMLPath != wantHTML {
		t.Errorf("ReportHTMLPath = %q, want %q", summary.ReportHTMLPath, wantHTML)
	}
	for _, path := range []string{wantMD, wantHTML} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		lower := strings.ToLower(string(data))
		for _, want := range []string{"cluster", "agreement", "latency"} {
			if !strings.Contains(lower, want) {
				t.Errorf("%s does not contain %q", path, want)
			}
		}
	}

	var modelCount, qwenCount, nomicCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(DISTINCT model) FROM article_embeddings
		WHERE model IN ('emb-qwen3', 'emb-nomic-moe')`).Scan(&modelCount); err != nil {
		t.Fatalf("count embedding models: %v", err)
	}
	if modelCount != 2 {
		t.Errorf("embedding model count = %d, want 2", modelCount)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM article_embeddings WHERE model = 'emb-qwen3' AND dims = 1024`).Scan(&qwenCount); err != nil {
		t.Fatalf("count emb-qwen3 rows: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM article_embeddings WHERE model = 'emb-nomic-moe' AND dims = 768`).Scan(&nomicCount); err != nil {
		t.Fatalf("count emb-nomic-moe rows: %v", err)
	}
	if qwenCount != articleCount || nomicCount != articleCount {
		t.Errorf("embedding rows = qwen3:%d nomic:%d, want %d each", qwenCount, nomicCount, articleCount)
	}

	after := evalTestSnapshot(t, ctx, pool)
	for table, want := range before {
		if got := after[table]; got != want {
			t.Errorf("table %s changed during cluster eval\nbefore: %s\nafter: %s", table, want, got)
		}
	}
}

func TestRunClusterEvalValidation(t *testing.T) {
	ctx := context.Background()
	base := EvalOptions{
		EmbedModels:   []string{"emb-qwen3"},
		DeciderModels: []string{"pplx-decider-v1.3"},
		OutDir:        t.TempDir(),
	}
	cases := []struct {
		name   string
		mutate func(*EvalOptions)
	}{
		{"missing out dir", func(opts *EvalOptions) { opts.OutDir = "" }},
		{"missing embed models", func(opts *EvalOptions) { opts.EmbedModels = nil }},
		{"missing decider models", func(opts *EvalOptions) { opts.DeciderModels = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			tc.mutate(&opts)
			if _, err := RunClusterEval(ctx, nil, nil, nil, nil, opts); err == nil {
				t.Fatal("RunClusterEval returned nil error, want validation error")
			}
		})
	}
}

func evalTestSeedFeed(t *testing.T, ctx context.Context, pool db.DB, url, title string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (kind, url, title) VALUES ('rss', $1, $2) RETURNING id`,
		url, title).Scan(&id); err != nil {
		t.Fatalf("seed feed %q: %v", title, err)
	}
	return id
}

func evalTestSeedArticle(t *testing.T, ctx context.Context, pool db.DB, feedID int64, guid, title, content string, publishedAt time.Time) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, title, content_text, published_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id`,
		feedID, guid, "https://example.com/"+guid, title, content, publishedAt).Scan(&id); err != nil {
		t.Fatalf("seed article %q: %v", title, err)
	}
	return id
}

func evalTestSeedCluster(t *testing.T, ctx context.Context, pool db.DB, headline string, distinctFeedCount int, articleIDs ...int64) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO story_clusters (headline, first_published_at, last_published_at, article_count, distinct_feed_count)
		VALUES ($1, now(), now(), $2, $3)
		RETURNING id`,
		headline, len(articleIDs), distinctFeedCount).Scan(&id); err != nil {
		t.Fatalf("seed cluster %q: %v", headline, err)
	}
	for _, articleID := range articleIDs {
		if _, err := pool.Exec(ctx,
			`INSERT INTO story_cluster_articles (cluster_id, article_id) VALUES ($1, $2)`, id, articleID); err != nil {
			t.Fatalf("seed cluster member %d: %v", articleID, err)
		}
	}
	return id
}

func evalTestSeedTopic(t *testing.T, ctx context.Context, pool db.DB, slug, name string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO topics (slug, name, description) VALUES ($1, $2, $3) RETURNING id`,
		slug, name, name+" description").Scan(&id); err != nil {
		t.Fatalf("seed topic %q: %v", slug, err)
	}
	return id
}

func evalTestSeedArticleTopic(t *testing.T, ctx context.Context, pool db.DB, articleID, topicID int64, confidence float64) {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES ($1, $2, $3)`,
		articleID, topicID, confidence); err != nil {
		t.Fatalf("seed article topic: %v", err)
	}
}

func evalTestSeedFeedback(t *testing.T, ctx context.Context, pool db.DB, targetType string, targetID int64, value int16) {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO feedback (target_type, target_id, value) VALUES ($1, $2, $3)`,
		targetType, targetID, value); err != nil {
		t.Fatalf("seed feedback %s/%d: %v", targetType, targetID, err)
	}
}

func evalTestSnapshot(t *testing.T, ctx context.Context, pool db.DB) map[string]string {
	t.Helper()
	queries := map[string]string{
		"articles": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.id), '')
			FROM articles x`,
		"story_clusters": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.id), '')
			FROM story_clusters x`,
		"story_cluster_articles": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.cluster_id, x.article_id), '')
			FROM story_cluster_articles x`,
		"topics": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.id), '')
			FROM topics x`,
		"article_topics": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.article_id, x.topic_id), '')
			FROM article_topics x`,
		"feedback": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.id), '')
			FROM feedback x`,
		"article_scores": `SELECT coalesce(string_agg(row_to_json(x)::text, E'\n' ORDER BY x.article_id), '')
			FROM article_scores x`,
	}
	if pool.Dialect() == db.SQLite {
		queries = evalTestSQLiteSnapshotQueries(t, ctx, pool)
	}
	snapshot := make(map[string]string, len(queries))
	for table, query := range queries {
		var value string
		if err := pool.QueryRow(ctx, query).Scan(&value); err != nil {
			t.Fatalf("snapshot %s: %v", table, err)
		}
		snapshot[table] = value
	}
	return snapshot
}

// evalTestSQLiteSnapshotQueries mirrors evalTestSnapshot's row_to_json
// queries on SQLite, which has no row_to_json. Each row becomes the quote()d
// value of every column, which also covers vector BLOBs.
func evalTestSQLiteSnapshotQueries(t *testing.T, ctx context.Context, pool db.DB) map[string]string {
	t.Helper()
	orderBy := map[string]string{
		"articles":               "x.id",
		"story_clusters":         "x.id",
		"story_cluster_articles": "x.cluster_id, x.article_id",
		"topics":                 "x.id",
		"article_topics":         "x.article_id, x.topic_id",
		"feedback":               "x.id",
		"article_scores":         "x.article_id",
	}
	queries := make(map[string]string, len(orderBy))
	for table, order := range orderBy {
		rows, err := pool.Query(ctx, `SELECT name FROM pragma_table_info($1) ORDER BY cid`, table)
		if err != nil {
			t.Fatalf("list %s columns: %v", table, err)
		}
		var columns []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatalf("scan %s column: %v", table, err)
			}
			columns = append(columns, "quote(x."+name+")")
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(columns) == 0 {
			t.Fatalf("list %s columns: %v (%d columns)", table, err, len(columns))
		}
		queries[table] = fmt.Sprintf(`SELECT coalesce(string_agg(%s, char(10) ORDER BY %s), '') FROM %s x`,
			strings.Join(columns, " || ',' || "), order, table)
	}
	return queries
}
