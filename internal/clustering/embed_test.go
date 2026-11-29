package clustering

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
)

var storyTestGUIDSeq atomic.Uint64

type storyTestArticleInput struct {
	FeedID        int64
	Title         string
	URL           string
	CanonicalURL  string
	LinkedURLs    []string
	ContentText   string
	ExtractedText string
	PublishedAt   time.Time
}

func storyTestFeed(t *testing.T, pool db.DB, title, feedURL string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO feeds (title, url) VALUES ($1, $2) RETURNING id`,
		title, feedURL).Scan(&id); err != nil {
		t.Fatalf("insert feed %q: %v", title, err)
	}
	return id
}

func storyTestInsertArticle(t *testing.T, pool db.DB, in storyTestArticleInput) int64 {
	t.Helper()
	if in.LinkedURLs == nil {
		in.LinkedURLs = []string{}
	}
	var id int64
	err := pool.QueryRow(context.Background(), `
		INSERT INTO articles (
			feed_id, guid, url, canonical_url, linked_urls, title,
			content_text, extracted_text, published_at
		) VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9)
		RETURNING id`,
		in.FeedID,
		fmt.Sprintf("story-test-guid-%d", storyTestGUIDSeq.Add(1)),
		in.URL,
		in.CanonicalURL,
		in.LinkedURLs,
		in.Title,
		in.ContentText,
		in.ExtractedText,
		in.PublishedAt,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert article %q: %v", in.Title, err)
	}
	return id
}

func storyTestInsertEmbedding(t *testing.T, pool db.DB, articleID int64, modelName string, vec []float32) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO article_embeddings (article_id, model, dims, embedding)
		VALUES ($1, $2, $3, $4)`,
		articleID, modelName, len(vec), db.NewVector(vec),
	); err != nil {
		t.Fatalf("insert embedding for article %d: %v", articleID, err)
	}
}

func storyTestReadEmbedding(t *testing.T, pool db.DB, articleID int64, modelName string) (int, []float32) {
	t.Helper()
	var (
		dims int
		vec  db.Vector
	)
	if err := pool.QueryRow(context.Background(), `
		SELECT dims, embedding
		FROM article_embeddings
		WHERE article_id = $1 AND model = $2`,
		articleID, modelName).Scan(&dims, &vec); err != nil {
		t.Fatalf("read embedding for article %d: %v", articleID, err)
	}
	return dims, vec.Slice()
}

func storyTestAssertVector(t *testing.T, label string, got, want []float32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d dims, want %d", label, len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-5 {
			t.Fatalf("%s: component %d = %v, want %v", label, i, got[i], want[i])
		}
	}
}

func storyTestUnitVector(dims int, values ...float32) []float32 {
	vec := make([]float32, dims)
	copy(vec, values)
	return vec
}

func storyTestPayloadArticleID(t *testing.T, payload any) int64 {
	t.Helper()
	m, ok := payload.(map[string]any)
	if !ok {
		t.Fatalf("payload = %T, want map[string]any", payload)
	}
	id, ok := m["article_id"].(int64)
	if !ok {
		t.Fatalf("payload article_id = %T, want int64", m["article_id"])
	}
	return id
}

type storyJob struct {
	Kind      string
	DedupeKey string
	Payload   any
}

type storyFakeEnqueuer struct {
	jobs []storyJob
	err  error
}

func (f *storyFakeEnqueuer) Enqueue(_ context.Context, kind string, dedupeKey string, payload any) error {
	if f.err != nil {
		return f.err
	}
	f.jobs = append(f.jobs, storyJob{Kind: kind, DedupeKey: dedupeKey, Payload: payload})
	return nil
}

type storyFakeEmbedder struct {
	calls     int
	model     string
	textCalls [][]string
	vectors   [][]float32
	err       error
}

func (f *storyFakeEmbedder) Embed(_ context.Context, modelName string, texts []string) ([][]float32, error) {
	f.calls++
	f.model = modelName
	f.textCalls = append(f.textCalls, append([]string{}, texts...))
	if f.err != nil {
		return nil, f.err
	}
	return f.vectors, nil
}

func TestArticleEmbedderCombinesExtractedTextAndEnqueuesDownstream(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	feedID := storyTestFeed(t, pool, "Feed One", "https://feed-one.example/rss")
	longExtract := strings.Repeat("Extracted detail. ", 200)
	articleID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:        feedID,
		Title:         "Acme unveils rocket",
		URL:           "https://feed-one.example/rocket",
		ContentText:   "  Short feed summary.  ",
		ExtractedText: "  " + longExtract + "  ",
		PublishedAt:   time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC),
	})

	embedder := &storyFakeEmbedder{vectors: [][]float32{{0.1, 0.2, 0.3, 0.4}}}
	enqueuer := &storyFakeEnqueuer{}
	embedderImpl := NewArticleEmbedder(pool, embedder, enqueuer, "test-embed")

	if err := embedderImpl.EmbedArticle(ctx, articleID); err != nil {
		t.Fatalf("EmbedArticle: %v", err)
	}

	if embedder.calls != 1 {
		t.Fatalf("embedder calls = %d, want 1", embedder.calls)
	}
	if embedder.model != "test-embed" {
		t.Fatalf("embedder model = %q, want test-embed", embedder.model)
	}
	if len(embedder.textCalls) != 1 || len(embedder.textCalls[0]) != 1 {
		t.Fatalf("embedder texts = %#v, want one call with one text", embedder.textCalls)
	}

	wantBodyRunes := []rune("Short feed summary.\n" + strings.TrimSpace(longExtract))
	if len(wantBodyRunes) > 1500 {
		wantBodyRunes = wantBodyRunes[:1500]
	}
	wantText := "Acme unveils rocket\n" + string(wantBodyRunes)
	if got := embedder.textCalls[0][0]; got != wantText {
		t.Fatalf("embedding text mismatch\n got: %q\nwant: %q", got, wantText)
	}

	dims, vec := storyTestReadEmbedding(t, pool, articleID, "test-embed")
	if dims != 4 {
		t.Fatalf("stored dims = %d, want 4", dims)
	}
	storyTestAssertVector(t, "stored embedding", vec, []float32{0.1, 0.2, 0.3, 0.4})

	wantJobs := []struct {
		kind string
		key  string
	}{
		{"story_cluster", fmt.Sprintf("story_cluster:%d", articleID)},
		{"topic_assign", fmt.Sprintf("topic_assign:%d", articleID)},
	}
	if len(enqueuer.jobs) != len(wantJobs) {
		t.Fatalf("enqueued %d jobs, want %d: %#v", len(enqueuer.jobs), len(wantJobs), enqueuer.jobs)
	}
	for i, want := range wantJobs {
		got := enqueuer.jobs[i]
		if got.Kind != want.kind || got.DedupeKey != want.key {
			t.Fatalf("job %d = (%q, %q), want (%q, %q)", i, got.Kind, got.DedupeKey, want.kind, want.key)
		}
		if gotID := storyTestPayloadArticleID(t, got.Payload); gotID != articleID {
			t.Fatalf("job %d payload article_id = %d, want %d", i, gotID, articleID)
		}
	}
}

func TestArticleEmbedderBatch(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()

	feedOne := storyTestFeed(t, pool, "Feed One", "https://feed-one.example/rss")
	feedTwo := storyTestFeed(t, pool, "Feed Two", "https://feed-two.example/rss")
	bodyOne := strings.Repeat("First article body text. ", 40)
	bodyTwo := strings.Repeat("Second article body text. ", 40)
	firstID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:        feedOne,
		Title:         "First batch article",
		URL:           "https://feed-one.example/first",
		ContentText:   bodyOne,
		ExtractedText: "Extracted text must not be appended when content is long.",
		PublishedAt:   time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC),
	})
	secondID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedTwo,
		Title:       "Second batch article",
		URL:         "https://feed-two.example/second",
		ContentText: bodyTwo,
		PublishedAt: time.Date(2026, 11, 20, 13, 0, 0, 0, time.UTC),
	})

	embedder := &storyFakeEmbedder{vectors: [][]float32{{1, 0, 0}, {0, 1, 0}}}
	enqueuer := &storyFakeEnqueuer{}
	embedderImpl := NewArticleEmbedder(pool, embedder, enqueuer, "batch-embed")

	if err := embedderImpl.EmbedBatch(ctx, []int64{firstID, secondID}); err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}

	if embedder.calls != 1 {
		t.Fatalf("embedder calls = %d, want 1", embedder.calls)
	}
	if len(embedder.textCalls) != 1 || len(embedder.textCalls[0]) != 2 {
		t.Fatalf("embedder texts = %#v, want one call with two texts", embedder.textCalls)
	}
	if got, want := embedder.textCalls[0][0], "First batch article\n"+strings.TrimSpace(bodyOne); got != want {
		t.Fatalf("first text = %q, want %q", got, want)
	}
	if got, want := embedder.textCalls[0][1], "Second batch article\n"+strings.TrimSpace(bodyTwo); got != want {
		t.Fatalf("second text = %q, want %q", got, want)
	}

	firstDims, firstVec := storyTestReadEmbedding(t, pool, firstID, "batch-embed")
	if firstDims != 3 {
		t.Fatalf("first dims = %d, want 3", firstDims)
	}
	storyTestAssertVector(t, "first embedding", firstVec, []float32{1, 0, 0})
	secondDims, secondVec := storyTestReadEmbedding(t, pool, secondID, "batch-embed")
	if secondDims != 3 {
		t.Fatalf("second dims = %d, want 3", secondDims)
	}
	storyTestAssertVector(t, "second embedding", secondVec, []float32{0, 1, 0})

	wantKeys := []string{
		fmt.Sprintf("story_cluster:%d", firstID),
		fmt.Sprintf("topic_assign:%d", firstID),
		fmt.Sprintf("story_cluster:%d", secondID),
		fmt.Sprintf("topic_assign:%d", secondID),
	}
	if len(enqueuer.jobs) != len(wantKeys) {
		t.Fatalf("enqueued %d jobs, want %d: %#v", len(enqueuer.jobs), len(wantKeys), enqueuer.jobs)
	}
	for i, wantKey := range wantKeys {
		got := enqueuer.jobs[i]
		if got.DedupeKey != wantKey {
			t.Fatalf("job %d dedupe key = %q, want %q", i, got.DedupeKey, wantKey)
		}
		wantKind := "topic_assign"
		if i%2 == 0 {
			wantKind = "story_cluster"
		}
		if got.Kind != wantKind {
			t.Fatalf("job %d kind = %q, want %q", i, got.Kind, wantKind)
		}
		wantArticle := firstID
		if i >= 2 {
			wantArticle = secondID
		}
		if gotID := storyTestPayloadArticleID(t, got.Payload); gotID != wantArticle {
			t.Fatalf("job %d payload article_id = %d, want %d", i, gotID, wantArticle)
		}
	}
}

func TestFormatEmbeddingInputModelLimits(t *testing.T) {
	longBody := strings.Repeat("word ", 1200)
	nomic := formatEmbeddingInput("emb-nomic-moe", "Headline", longBody, "")
	if n := len([]rune(nomic)); n > 900 {
		t.Fatalf("emb-nomic-moe input length = %d runes, want <= 900", n)
	}
	granite := formatEmbeddingInput("emb-granite", "Headline", longBody, "")
	if n := len([]rune(granite)); n > 900 {
		t.Fatalf("emb-granite input length = %d runes, want <= 900", n)
	}
	qwen := formatEmbeddingInput("emb-qwen3", "Headline", longBody, "")
	if n := len([]rune(qwen)); n > 1600 || n < 1400 {
		t.Fatalf("emb-qwen3 input length = %d runes, want around 1500", n)
	}
}
