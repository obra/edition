package clustering

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
)

type storyFakeDecider struct {
	calls        int
	model        string
	states       []string
	promptSets   []map[string]string
	scoresByCall []map[string]float64
	err          error
}

func (d *storyFakeDecider) Decide(_ context.Context, modelName, state string, prompts map[string]string) (map[string]float64, error) {
	d.calls++
	d.model = modelName
	d.states = append(d.states, state)
	copied := make(map[string]string, len(prompts))
	for key, value := range prompts {
		copied[key] = value
	}
	d.promptSets = append(d.promptSets, copied)
	if d.err != nil {
		return nil, d.err
	}
	if d.calls-1 < len(d.scoresByCall) {
		return d.scoresByCall[d.calls-1], nil
	}
	return map[string]float64{}, nil
}

type storyTestClusterRow struct {
	Headline             string
	ArticleCount         int
	DistinctFeedCount    int
	FirstPublishedAt     time.Time
	LastPublishedAt      time.Time
	OverviewArticleCount int
	Centroid             []float32
}

func storyTestInsertCluster(t *testing.T, pool db.DB, headline string, articleCount int, first, last time.Time) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO story_clusters (
			headline, first_published_at, last_published_at, article_count, distinct_feed_count
		) VALUES ($1, $2, $3, $4, $5)
		RETURNING id`,
		headline, first, last, articleCount, articleCount,
	).Scan(&id); err != nil {
		t.Fatalf("insert cluster %q: %v", headline, err)
	}
	return id
}

func storyTestAttachClusterArticle(t *testing.T, pool db.DB, clusterID, articleID int64, score float64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO story_cluster_articles (cluster_id, article_id, match_score)
		VALUES ($1, $2, $3)`,
		clusterID, articleID, score,
	); err != nil {
		t.Fatalf("attach article %d to cluster %d: %v", articleID, clusterID, err)
	}
}

func storyTestLoadCluster(t *testing.T, pool db.DB, clusterID int64) storyTestClusterRow {
	t.Helper()
	var (
		row      storyTestClusterRow
		centroid db.Vector
	)
	if err := pool.QueryRow(context.Background(), `
		SELECT headline, article_count, distinct_feed_count,
			first_published_at, last_published_at, overview_article_count,
			centroid
		FROM story_clusters
		WHERE id = $1`, clusterID).Scan(
		&row.Headline,
		&row.ArticleCount,
		&row.DistinctFeedCount,
		&row.FirstPublishedAt,
		&row.LastPublishedAt,
		&row.OverviewArticleCount,
		&centroid,
	); err != nil {
		t.Fatalf("load cluster %d: %v", clusterID, err)
	}
	row.Centroid = centroid.Slice()
	return row
}

func storyTestMatchScore(t *testing.T, pool db.DB, clusterID, articleID int64) float64 {
	t.Helper()
	var score float64
	if err := pool.QueryRow(context.Background(), `
		SELECT match_score FROM story_cluster_articles
		WHERE cluster_id = $1 AND article_id = $2`,
		clusterID, articleID).Scan(&score); err != nil {
		t.Fatalf("load match score for article %d: %v", articleID, err)
	}
	return score
}

func storyTestPayloadClusterID(t *testing.T, payload any) int64 {
	t.Helper()
	m, ok := payload.(map[string]any)
	if !ok {
		t.Fatalf("payload = %T, want map[string]any", payload)
	}
	id, ok := m["cluster_id"].(int64)
	if !ok {
		t.Fatalf("payload cluster_id = %T, want int64", m["cluster_id"])
	}
	return id
}

func TestStoryClustererLinkOverlapAndVectorMatch(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	sharedLink := "https://news.example.com/acme-rocket"

	feedA := storyTestFeed(t, pool, "Feed A", "https://a.example/rss")
	feedB := storyTestFeed(t, pool, "Feed B", "https://b.example/rss")
	feedC := storyTestFeed(t, pool, "Feed C", "https://c.example/rss")
	feedD := storyTestFeed(t, pool, "Feed D", "https://d.example/rss")

	articleA := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:        feedA,
		Title:         "Acme unveils rocket",
		URL:           "https://a.example/rocket",
		LinkedURLs:    []string{sharedLink},
		ContentText:   "Feed A short take on the rocket.",
		ExtractedText: "Feed A extracted detail about the rocket reveal.",
		PublishedAt:   t0,
	})
	articleB := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedB,
		Title:       "Acme rocket prep begins",
		URL:         "https://b.example/rocket",
		LinkedURLs:  []string{sharedLink},
		ContentText: "Feed B coverage of the rocket prep.",
		PublishedAt: t0.Add(-2 * time.Hour),
	})
	articleC := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedC,
		Title:       "Unrelated market report",
		URL:         "https://c.example/markets",
		ContentText: "Feed C covers a completely different story.",
		PublishedAt: t0.Add(-1 * time.Hour),
	})
	storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedC,
		Title:       "Ancient coverage of the same launch",
		URL:         "https://c.example/ancient-rocket",
		LinkedURLs:  []string{sharedLink},
		ContentText: "Coverage from outside the 72 hour window.",
		PublishedAt: t0.Add(-73 * time.Hour),
	})

	vecA := storyTestUnitVector(1024, 3, 4)
	vecB := storyTestUnitVector(1024, 6, 8)
	vecC := storyTestUnitVector(1024, 0, 0, 1)
	storyTestInsertEmbedding(t, pool, articleA, "test-embed", vecA)
	storyTestInsertEmbedding(t, pool, articleB, "test-embed", vecB)
	storyTestInsertEmbedding(t, pool, articleC, "test-embed", vecC)

	decider := &storyFakeDecider{scoresByCall: []map[string]float64{
		{"cand_1": 0.95},
		{"cand_1": 0.88},
	}}
	enqueuer := &storyFakeEnqueuer{}
	clusterer := NewStoryClusterer(pool, decider, enqueuer, StoryConfig{
		EmbedModel:   "test-embed",
		DeciderModel: "test-decider",
	})

	clusterID, err := clusterer.ClusterArticle(ctx, articleA)
	if err != nil {
		t.Fatalf("ClusterArticle(A): %v", err)
	}
	if clusterID == 0 {
		t.Fatal("ClusterArticle(A) returned cluster id 0, want a new cluster")
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
	if decider.model != "test-decider" {
		t.Fatalf("decider model = %q, want test-decider", decider.model)
	}
	if len(decider.promptSets[0]) != 1 {
		t.Fatalf("decider prompts = %#v, want one candidate", decider.promptSets[0])
	}
	firstState := decider.states[0]
	for _, want := range []string{
		"Acme unveils rocket",
		"Acme rocket prep begins",
		"news.example.com",
	} {
		if !strings.Contains(firstState, want) {
			t.Fatalf("decider state missing %q: %q", want, firstState)
		}
	}
	if strings.Contains(firstState, "Ancient coverage of the same launch") {
		t.Fatalf("decider state includes article outside the 72h window: %q", firstState)
	}
	question := decider.promptSets[0]["cand_1"]
	if !strings.Contains(question, "same specific news event") {
		t.Fatalf("candidate prompt = %q, want exact-event wording", question)
	}

	row := storyTestLoadCluster(t, pool, clusterID)
	if row.Headline != "Acme rocket prep begins" {
		t.Fatalf("headline = %q, want earliest article title", row.Headline)
	}
	if row.ArticleCount != 2 {
		t.Fatalf("article count = %d, want 2", row.ArticleCount)
	}
	if row.DistinctFeedCount != 2 {
		t.Fatalf("distinct feed count = %d, want 2", row.DistinctFeedCount)
	}
	if !row.FirstPublishedAt.Equal(t0.Add(-2 * time.Hour)) {
		t.Fatalf("first published = %v, want %v", row.FirstPublishedAt, t0.Add(-2*time.Hour))
	}
	if !row.LastPublishedAt.Equal(t0) {
		t.Fatalf("last published = %v, want %v", row.LastPublishedAt, t0)
	}
	storyTestAssertVector(t, "initial centroid", row.Centroid, storyTestUnitVector(1024, 0.6, 0.8))

	if score := storyTestMatchScore(t, pool, clusterID, articleB); math.Abs(score-1.0) > 1e-5 {
		t.Fatalf("existing article match score = %v, want 1.0", score)
	}
	if score := storyTestMatchScore(t, pool, clusterID, articleA); math.Abs(score-0.95) > 1e-5 {
		t.Fatalf("new article match score = %v, want 0.95", score)
	}

	if len(enqueuer.jobs) != 1 {
		t.Fatalf("enqueued %d jobs, want 1: %#v", len(enqueuer.jobs), enqueuer.jobs)
	}
	overviewJob := enqueuer.jobs[0]
	if overviewJob.Kind != "cluster_overview" {
		t.Fatalf("job kind = %q, want cluster_overview", overviewJob.Kind)
	}
	if want := fmt.Sprintf("cluster_overview:%d:2", clusterID); overviewJob.DedupeKey != want {
		t.Fatalf("job dedupe key = %q, want %q", overviewJob.DedupeKey, want)
	}
	if got := storyTestPayloadClusterID(t, overviewJob.Payload); got != clusterID {
		t.Fatalf("job payload cluster_id = %d, want %d", got, clusterID)
	}

	// An article already in a cluster returns its cluster without another decision.
	existingID, err := clusterer.ClusterArticle(ctx, articleB)
	if err != nil {
		t.Fatalf("ClusterArticle(B): %v", err)
	}
	if existingID != clusterID {
		t.Fatalf("existing article cluster id = %d, want %d", existingID, clusterID)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls after existing cluster lookup = %d, want 1", decider.calls)
	}
	if len(enqueuer.jobs) != 1 {
		t.Fatalf("jobs after existing cluster lookup = %d, want 1", len(enqueuer.jobs))
	}
	if got := storyTestLoadCluster(t, pool, clusterID); got.ArticleCount != 2 {
		t.Fatalf("article count after existing lookup = %d, want 2", got.ArticleCount)
	}

	// A fourth article matches by centroid similarity and joins the existing cluster.
	articleD := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedD,
		Title:       "Acme rocket lifts off",
		URL:         "https://d.example/liftoff",
		ContentText: "Feed D reports the launch itself.",
		PublishedAt: t0.Add(time.Hour),
	})
	storyTestInsertEmbedding(t, pool, articleD, "test-embed", storyTestUnitVector(1024, 0.6, 0.8))

	gotClusterID, err := clusterer.ClusterArticle(ctx, articleD)
	if err != nil {
		t.Fatalf("ClusterArticle(D): %v", err)
	}
	if gotClusterID != clusterID {
		t.Fatalf("ClusterArticle(D) cluster id = %d, want %d", gotClusterID, clusterID)
	}
	if decider.calls != 2 {
		t.Fatalf("decider calls = %d, want 2", decider.calls)
	}
	if len(decider.promptSets[1]) != 1 {
		t.Fatalf("second decider prompts = %#v, want one candidate", decider.promptSets[1])
	}
	if !strings.Contains(decider.states[1], "Acme rocket lifts off") {
		t.Fatalf("second decider state missing new article title: %q", decider.states[1])
	}
	if !strings.Contains(decider.states[1], "Acme rocket prep begins") {
		t.Fatalf("second decider state missing cluster headline: %q", decider.states[1])
	}

	row = storyTestLoadCluster(t, pool, clusterID)
	if row.ArticleCount != 3 {
		t.Fatalf("article count after attach = %d, want 3", row.ArticleCount)
	}
	if row.DistinctFeedCount != 3 {
		t.Fatalf("distinct feed count after attach = %d, want 3", row.DistinctFeedCount)
	}
	if !row.FirstPublishedAt.Equal(t0.Add(-2 * time.Hour)) {
		t.Fatalf("first published after attach = %v", row.FirstPublishedAt)
	}
	if !row.LastPublishedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("last published after attach = %v, want %v", row.LastPublishedAt, t0.Add(time.Hour))
	}
	storyTestAssertVector(t, "centroid after attach", row.Centroid, storyTestUnitVector(1024, 0.6, 0.8))

	if len(enqueuer.jobs) != 2 {
		t.Fatalf("enqueued %d jobs, want 2: %#v", len(enqueuer.jobs), enqueuer.jobs)
	}
	if want := fmt.Sprintf("cluster_overview:%d:3", clusterID); enqueuer.jobs[1].DedupeKey != want {
		t.Fatalf("second job dedupe key = %q, want %q", enqueuer.jobs[1].DedupeKey, want)
	}

	// A link-matching article outside every candidate window stays standalone.
	articleE := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedD,
		Title:       "Late follow-up on the rocket",
		URL:         "https://d.example/late",
		LinkedURLs:  []string{sharedLink},
		ContentText: "Published well after the cluster window.",
		PublishedAt: t0.Add(100 * time.Hour),
	})
	storyTestInsertEmbedding(t, pool, articleE, "test-embed", storyTestUnitVector(1024, 0.6, 0.8))

	lateClusterID, err := clusterer.ClusterArticle(ctx, articleE)
	if err != nil {
		t.Fatalf("ClusterArticle(E): %v", err)
	}
	if lateClusterID != 0 {
		t.Fatalf("ClusterArticle(E) cluster id = %d, want 0", lateClusterID)
	}
	if decider.calls != 2 {
		t.Fatalf("decider calls after out-of-window article = %d, want 2", decider.calls)
	}
	if len(enqueuer.jobs) != 2 {
		t.Fatalf("jobs after out-of-window article = %d, want 2", len(enqueuer.jobs))
	}
	var linked int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM story_cluster_articles WHERE article_id = $1`, articleE).Scan(&linked); err != nil {
		t.Fatalf("count out-of-window membership: %v", err)
	}
	if linked != 0 {
		t.Fatalf("out-of-window article joined %d clusters, want 0", linked)
	}
}

func TestStoryClustererNoMatchLeavesStandalone(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	feedA := storyTestFeed(t, pool, "Feed A", "https://a.example/rss")
	feedB := storyTestFeed(t, pool, "Feed B", "https://b.example/rss")
	articleA := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedA,
		Title:       "New article with no match",
		URL:         "https://a.example/new",
		ContentText: "Text for the new article.",
		PublishedAt: t0,
	})
	articleB := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedB,
		Title:       "Similar but insufficient candidate",
		URL:         "https://b.example/other",
		ContentText: "Text for the candidate article.",
		PublishedAt: t0.Add(-time.Hour),
	})
	storyTestInsertEmbedding(t, pool, articleA, "test-embed", []float32{1, 0, 0})
	storyTestInsertEmbedding(t, pool, articleB, "test-embed", []float32{1, 0, 0})

	decider := &storyFakeDecider{scoresByCall: []map[string]float64{{}}}
	enqueuer := &storyFakeEnqueuer{}
	clusterer := NewStoryClusterer(pool, decider, enqueuer, StoryConfig{
		EmbedModel:   "test-embed",
		DeciderModel: "test-decider",
	})

	clusterID, err := clusterer.ClusterArticle(ctx, articleA)
	if err != nil {
		t.Fatalf("ClusterArticle: %v", err)
	}
	if clusterID != 0 {
		t.Fatalf("cluster id = %d, want 0", clusterID)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
	if len(decider.promptSets[0]) != 1 {
		t.Fatalf("decider prompts = %#v, want one candidate", decider.promptSets[0])
	}
	if len(enqueuer.jobs) != 0 {
		t.Fatalf("jobs = %#v, want none", enqueuer.jobs)
	}

	var clusters, memberships int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM story_clusters`).Scan(&clusters); err != nil {
		t.Fatalf("count clusters: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM story_cluster_articles`).Scan(&memberships); err != nil {
		t.Fatalf("count cluster memberships: %v", err)
	}
	if clusters != 0 || memberships != 0 {
		t.Fatalf("clusters = %d, memberships = %d, want 0 and 0", clusters, memberships)
	}
}

func TestShouldRefreshOverviewThrottle(t *testing.T) {
	cases := []struct {
		articleCount  int
		overviewCount int
		want          bool
	}{
		{2, 0, true},
		{3, 2, false},
		{4, 2, true},
		{5, 4, false},
		{7, 4, true},
		{8, 7, false},
		{12, 7, true},
		{13, 12, false},
		{17, 12, true},
	}
	for _, tc := range cases {
		if got := ShouldRefreshOverview(tc.articleCount, tc.overviewCount); got != tc.want {
			t.Errorf("ShouldRefreshOverview(%d, %d) = %v, want %v",
				tc.articleCount, tc.overviewCount, got, tc.want)
		}
	}
}

func TestStoryClustererZeroNormCentroidStaysNull(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	sharedLink := "https://news.example.com/opposite-vectors"

	feedA := storyTestFeed(t, pool, "Feed A", "https://a.example/rss")
	feedB := storyTestFeed(t, pool, "Feed B", "https://b.example/rss")
	articleA := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedA,
		Title:       "Rocket story from one side",
		URL:         "https://a.example/rocket",
		LinkedURLs:  []string{sharedLink},
		ContentText: "Content from feed A.",
		PublishedAt: t0,
	})
	articleB := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedB,
		Title:       "Rocket story from the other side",
		URL:         "https://b.example/rocket",
		LinkedURLs:  []string{sharedLink},
		ContentText: "Content from feed B.",
		PublishedAt: t0.Add(-time.Hour),
	})
	storyTestInsertEmbedding(t, pool, articleA, "test-embed", []float32{1, 0, 0})
	storyTestInsertEmbedding(t, pool, articleB, "test-embed", []float32{-1, 0, 0})

	decider := &storyFakeDecider{scoresByCall: []map[string]float64{{"cand_1": 0.9}}}
	enqueuer := &storyFakeEnqueuer{}
	clusterer := NewStoryClusterer(pool, decider, enqueuer, StoryConfig{
		EmbedModel:   "test-embed",
		DeciderModel: "test-decider",
	})

	clusterID, err := clusterer.ClusterArticle(ctx, articleA)
	if err != nil {
		t.Fatalf("ClusterArticle: %v", err)
	}
	if clusterID == 0 {
		t.Fatal("ClusterArticle returned cluster id 0, want a new cluster")
	}

	var centroidIsNull bool
	if err := pool.QueryRow(ctx,
		`SELECT centroid IS NULL FROM story_clusters WHERE id = $1`, clusterID).Scan(&centroidIsNull); err != nil {
		t.Fatalf("read centroid nullability: %v", err)
	}
	if !centroidIsNull {
		t.Fatal("centroid is not NULL for a zero-norm pair, want NULL")
	}
}

func TestStoryClustererChoosesHighestScoringCandidate(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	feedA := storyTestFeed(t, pool, "Feed A", "https://a.example/rss")
	feedB := storyTestFeed(t, pool, "Feed B", "https://b.example/rss")
	feedC := storyTestFeed(t, pool, "Feed C", "https://c.example/rss")
	articleA := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedA,
		Title:       "New rocket story",
		URL:         "https://a.example/new",
		ContentText: "Content for the new article.",
		PublishedAt: t0,
	})
	articleB := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedB,
		Title:       "Closest rocket story",
		URL:         "https://b.example/closest",
		ContentText: "Content for the closest candidate.",
		PublishedAt: t0.Add(-2 * time.Hour),
	})
	articleC := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:      feedC,
		Title:       "Second-closest rocket story",
		URL:         "https://c.example/second",
		ContentText: "Content for the second candidate.",
		PublishedAt: t0.Add(-time.Hour),
	})
	storyTestInsertEmbedding(t, pool, articleA, "test-embed", []float32{1, 0, 0})
	storyTestInsertEmbedding(t, pool, articleB, "test-embed", []float32{1, 0, 0})
	storyTestInsertEmbedding(t, pool, articleC, "test-embed", []float32{0.95, 0.3122499, 0})

	decider := &storyFakeDecider{scoresByCall: []map[string]float64{{
		"cand_1": 0.75,
		"cand_2": 0.9,
	}}}
	enqueuer := &storyFakeEnqueuer{}
	clusterer := NewStoryClusterer(pool, decider, enqueuer, StoryConfig{
		EmbedModel:   "test-embed",
		DeciderModel: "test-decider",
	})

	clusterID, err := clusterer.ClusterArticle(ctx, articleA)
	if err != nil {
		t.Fatalf("ClusterArticle: %v", err)
	}
	if clusterID == 0 {
		t.Fatal("ClusterArticle returned cluster id 0, want a new cluster")
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
	if len(decider.promptSets[0]) != 2 {
		t.Fatalf("decider prompts = %#v, want two candidates", decider.promptSets[0])
	}
	if !strings.Contains(decider.states[0], "Closest rocket story") ||
		!strings.Contains(decider.states[0], "Second-closest rocket story") {
		t.Fatalf("decider state missing candidates: %q", decider.states[0])
	}

	row := storyTestLoadCluster(t, pool, clusterID)
	if row.Headline != "Second-closest rocket story" {
		t.Fatalf("headline = %q, want highest-scoring candidate title", row.Headline)
	}
	if row.ArticleCount != 2 {
		t.Fatalf("article count = %d, want 2", row.ArticleCount)
	}
	if score := storyTestMatchScore(t, pool, clusterID, articleC); math.Abs(score-1.0) > 1e-5 {
		t.Fatalf("candidate match score = %v, want 1.0", score)
	}
	if score := storyTestMatchScore(t, pool, clusterID, articleA); math.Abs(score-0.9) > 1e-5 {
		t.Fatalf("new article match score = %v, want 0.9", score)
	}
	var closestMemberships int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM story_cluster_articles WHERE article_id = $1`, articleB).Scan(&closestMemberships); err != nil {
		t.Fatalf("count closest candidate memberships: %v", err)
	}
	if closestMemberships != 0 {
		t.Fatalf("lower-scoring candidate joined %d clusters, want 0", closestMemberships)
	}
}

func TestStoryCombineCandidatesCapsAtMax(t *testing.T) {
	many := make([]storyCandidate, 25)
	for i := range many {
		many[i] = storyCandidate{
			kind:  "article",
			id:    int64(i + 1),
			title: fmt.Sprintf("Deal post %d", i+1),
		}
	}
	got := storyCombineCandidates(many)
	if len(got) > storyMaxCandidates {
		t.Fatalf("storyCombineCandidates returned %d candidates, want <= %d", len(got), storyMaxCandidates)
	}
	if len(got) != storyMaxCandidates {
		t.Fatalf("storyCombineCandidates returned %d candidates, want %d", len(got), storyMaxCandidates)
	}
}

func TestStoryCombineCandidatesReservesSlotsForVectorClusters(t *testing.T) {
	links := make([]storyCandidate, 10)
	for i := range links {
		links[i] = storyCandidate{kind: "article", id: int64(i + 1), title: fmt.Sprintf("Link %d", i+1)}
	}
	clusters := []storyCandidate{
		{kind: "cluster", id: 76, title: "OpenAI countersues Apple"},
		{kind: "cluster", id: 77, title: "Other cluster"},
	}
	got := storyCombineCandidates(links, clusters, nil)
	if len(got) != storyMaxCandidates {
		t.Fatalf("len(got) = %d, want %d", len(got), storyMaxCandidates)
	}
	found76 := false
	for _, c := range got {
		if c.kind == "cluster" && c.id == 76 {
			found76 = true
		}
	}
	if !found76 {
		t.Fatalf("vector cluster 76 was starved out of combined candidates: %#v", got)
	}
}

func TestStoryClustererIgnoresHomepageLinksAndCrossMatchesCanonicalToLinked(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	techmemeFeed := storyTestFeed(t, pool, "Techmeme", "https://techmeme.example/feed")
	dfFeed := storyTestFeed(t, pool, "Daring Fireball", "https://df.example/feed")
	engadgetFeed := storyTestFeed(t, pool, "Engadget", "https://engadget.example/feed")

	// Seed 12 unrelated Techmeme articles that all share the bare FT homepage link.
	for i := 0; i < 12; i++ {
		id := storyTestInsertArticle(t, pool, storyTestArticleInput{
			FeedID:       techmemeFeed,
			Title:        fmt.Sprintf("Unrelated FT post %d", i),
			URL:          fmt.Sprintf("https://techmeme.example/ft-%d", i),
			CanonicalURL: fmt.Sprintf("https://techmeme.example/ft-%d", i),
			LinkedURLs:   []string{"https://www.ft.com/", fmt.Sprintf("https://www.ft.com/content/other-%d", i)},
			ContentText:  "Unrelated finance story",
			PublishedAt:  now.Add(-time.Duration(i+1) * time.Hour),
		})
		storyTestInsertEmbedding(t, pool, id, "emb-test", []float32{0, 1, 0})
	}

	// Seed Daring Fireball + Engadget already clustered on OpenAI countersues Apple,
	// where Daring Fireball stores the FT article in canonical_url (not linked_urls).
	dfID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:       dfFeed,
		Title:        "OpenAI Countersues Apple for Stealing Trade Secrets",
		URL:          "https://www.ft.com/content/af599e07",
		CanonicalURL: "https://www.ft.com/content/af599e07",
		LinkedURLs:   []string{"https://daringfireball.example/linked/openai"},
		ContentText:  "FT reports OpenAI countersued Apple.",
		PublishedAt:  now.Add(-30 * time.Minute),
	})
	storyTestInsertEmbedding(t, pool, dfID, "emb-test", []float32{1, 0, 0})

	engadgetID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:       engadgetFeed,
		Title:        "OpenAI countersues Apple and accuses it of stealing trade secrets",
		URL:          "https://engadget.example/openai-apple",
		CanonicalURL: "https://engadget.example/openai-apple",
		LinkedURLs:   []string{},
		ContentText:  "Engadget reports OpenAI countersued Apple.",
		PublishedAt:  now.Add(-1 * time.Hour),
	})
	storyTestInsertEmbedding(t, pool, engadgetID, "emb-test", []float32{1, 0, 0})

	decider := &storyFakeDecider{scoresByCall: []map[string]float64{{"cand_1": 0.99}}}
	enqueuer := &storyFakeEnqueuer{}
	clusterer := NewStoryClusterer(pool, decider, enqueuer, StoryConfig{
		EmbedModel:      "emb-test",
		DeciderModel:    "djev",
		SimThreshold:    0.72,
		DecideThreshold: 0.70,
		WindowHours:     72,
	})
	existingClusterID, err := clusterer.ClusterArticle(ctx, dfID)
	if err != nil || existingClusterID == 0 {
		t.Fatalf("ClusterArticle(dfID) = (%d, %v), want existing cluster", existingClusterID, err)
	}

	// Now ingest the Techmeme post whose linked_urls has BOTH the bare FT homepage
	// and the specific FT article URL matching Daring Fireball's canonical_url.
	techmemeID := storyTestInsertArticle(t, pool, storyTestArticleInput{
		FeedID:       techmemeFeed,
		Title:        "OpenAI countersues Apple for allegedly stealing trade secrets (Financial Times)",
		URL:          "https://techmeme.example/p12",
		CanonicalURL: "https://techmeme.example/p12",
		LinkedURLs:   []string{"https://www.ft.com/", "https://www.ft.com/content/af599e07"},
		ContentText:  "Financial Times reports OpenAI countersued Apple.",
		PublishedAt:  now.Add(-2 * time.Hour),
	})
	storyTestInsertEmbedding(t, pool, techmemeID, "emb-test", []float32{0.98, 0.2, 0})

	decider2 := &storyFakeDecider{scoresByCall: []map[string]float64{{"cand_1": 0.95}}}
	clusterer2 := NewStoryClusterer(pool, decider2, enqueuer, StoryConfig{
		EmbedModel:      "emb-test",
		DeciderModel:    "djev",
		SimThreshold:    0.72,
		DecideThreshold: 0.70,
		WindowHours:     72,
	})
	gotClusterID, err := clusterer2.ClusterArticle(ctx, techmemeID)
	if err != nil {
		t.Fatalf("ClusterArticle(techmemeID): %v", err)
	}
	if gotClusterID != existingClusterID {
		t.Fatalf("techmemeID cluster = %d, want existing cluster %d (candidates state: %v)",
			gotClusterID, existingClusterID, decider2.states)
	}
	// Bare homepage https://www.ft.com/ must NOT pull unrelated FT posts into candidates.
	if len(decider2.states) > 0 && strings.Contains(decider2.states[0], "Unrelated FT post") {
		t.Fatalf("unrelated FT homepage candidates leaked into decider state: %q", decider2.states[0])
	}
}
