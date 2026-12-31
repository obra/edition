package clustering

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

const (
	topicTestDims  = 1024
	topicTestModel = "test-embed"
)

// topicStubDecider is a hand-written model.Decider fake. It records the one
// batched decision call so tests can assert that candidates were batched.
type topicStubDecider struct {
	scores      map[string]float64
	err         error
	calls       int
	lastModel   string
	lastState   string
	lastPrompts map[string]string
}

func (d *topicStubDecider) Decide(_ context.Context, model string, state string, prompts map[string]string) (map[string]float64, error) {
	d.calls++
	d.lastModel = model
	d.lastState = state
	d.lastPrompts = prompts
	if d.err != nil {
		return nil, d.err
	}
	return d.scores, nil
}

// topicStubLLM is a hand-written model.TextGenerator fake. It unmarshals a
// canned plan into whatever plan struct the manager supplies.
type topicStubLLM struct {
	planJSON         string
	err              error
	calls            int
	lastModel        string
	lastInstructions string
	lastInput        string
}

func (l *topicStubLLM) GenerateJSON(_ context.Context, model string, instructions string, input string, out any) error {
	l.calls++
	l.lastModel = model
	l.lastInstructions = instructions
	l.lastInput = input
	if l.err != nil {
		return l.err
	}
	return json.Unmarshal([]byte(l.planJSON), out)
}

var (
	_ model.Decider       = (*topicStubDecider)(nil)
	_ model.TextGenerator = (*topicStubLLM)(nil)
)

func topicSeedFeed(t *testing.T, pool *db.DB) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	if err := pool.WriteQueryRow(ctx,
		`INSERT INTO feeds (url, title) VALUES (?, ?) RETURNING id`,
		"https://example.com/feed.xml", "Test Feed",
	).Scan(&id); err != nil {
		t.Fatalf("seed feed: %v", err)
	}
	return id
}

func topicSeedArticle(t *testing.T, pool *db.DB, feedID int64, index int, title, contentText, extractedText string, publishedAt time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	if err := pool.WriteQueryRow(ctx,
		`INSERT INTO articles (feed_id, guid, url, title, content_text, extracted_text, published_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		feedID,
		fmt.Sprintf("guid-%d", index),
		fmt.Sprintf("https://example.com/article/%d", index),
		title, contentText, extractedText, db.FormatTime(publishedAt),
	).Scan(&id); err != nil {
		t.Fatalf("seed article %q: %v", title, err)
	}
	return id
}

func topicSeedEmbedding(t *testing.T, pool *db.DB, articleID int64, modelName string, vec []float32) {
	t.Helper()
	ctx := context.Background()
	if err := db.UpsertArticleEmbedding(ctx, pool, articleID, modelName, vec); err != nil {
		t.Fatalf("seed embedding for article %d: %v", articleID, err)
	}
}

func topicSeedTopic(t *testing.T, pool *db.DB, slug, name, description, status string) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	if err := pool.WriteQueryRow(ctx,
		`INSERT INTO topics (slug, name, description, status)
		 VALUES (?, ?, ?, ?) RETURNING id`,
		slug, name, description, status,
	).Scan(&id); err != nil {
		t.Fatalf("seed topic %q: %v", slug, err)
	}
	return id
}

func topicSetTopicCentroid(t *testing.T, pool *db.DB, topicID int64, modelName string, vec []float32) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`UPDATE topics
		 SET embedding_model = ?, centroid_dims = ?, centroid = ?
		 WHERE id = ?`,
		modelName, len(vec), db.EncodeVector(vec), topicID,
	); err != nil {
		t.Fatalf("set centroid for topic %d: %v", topicID, err)
	}
}

func topicTestNorm(vec []float32) float64 {
	var sum float64
	for _, x := range vec {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func topicTestParseVector(t *testing.T, blob []byte) []float32 {
	t.Helper()
	vec, err := db.DecodeVector(blob)
	if err != nil {
		t.Fatalf("decode vector: %v", err)
	}
	return vec
}

func topicTestRequireUnitNorm(t *testing.T, name string, vec []float32) {
	t.Helper()
	if len(vec) == 0 {
		t.Fatalf("%s: vector is empty", name)
	}
	if norm := topicTestNorm(vec); math.Abs(norm-1) > 1e-5 {
		t.Fatalf("%s: norm = %v, want 1", name, norm)
	}
}

// topicGroupVector makes a vector dominated by one axis with small noise, so
// groups that use different axes are far apart in cosine distance.
func topicGroupVector(dims, axis int, seed int64) []float32 {
	vec := make([]float32, dims)
	vec[axis] = 1
	rng := rand.New(rand.NewSource(seed))
	for i := 0; i < 12; i++ {
		idx := rng.Intn(dims)
		vec[idx] += float32(rng.NormFloat64() * 0.01)
	}
	return vec
}

func TestSphericalKMeansSeparatesSyntheticClusters(t *testing.T) {
	dirs := [][3]float32{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	rng := rand.New(rand.NewSource(99))

	vectors := make([][]float32, 0, 30)
	groupOf := make([]int, 0, 30)
	for g := 0; g < 3; g++ {
		for i := 0; i < 10; i++ {
			vec := make([]float32, 3)
			for d := 0; d < 3; d++ {
				vec[d] = dirs[g][d] + float32(rng.NormFloat64()*0.01)
			}
			vectors = append(vectors, vec)
			groupOf = append(groupOf, g)
		}
	}

	assignments, centroids := SphericalKMeans(vectors, 3, 25, 7)
	if len(assignments) != len(vectors) {
		t.Fatalf("len(assignments) = %d, want %d", len(assignments), len(vectors))
	}
	if len(centroids) != 3 {
		t.Fatalf("len(centroids) = %d, want 3", len(centroids))
	}

	clusterForGroup := make(map[int]int, 3)
	for i, g := range groupOf {
		cluster := assignments[i]
		if existing, ok := clusterForGroup[g]; ok {
			if cluster != existing {
				t.Fatalf("group %d split across clusters %d and %d", g, existing, cluster)
			}
			continue
		}
		clusterForGroup[g] = cluster
	}
	if len(clusterForGroup) != 3 {
		t.Fatalf("groups mapped to %d clusters, want 3 distinct clusters", len(clusterForGroup))
	}
	for _, centroid := range centroids {
		topicTestRequireUnitNorm(t, "centroid", centroid)
	}

	againAssignments, againCentroids := SphericalKMeans(vectors, 3, 25, 7)
	if !reflect.DeepEqual(assignments, againAssignments) {
		t.Fatalf("assignments are not deterministic: %v != %v", assignments, againAssignments)
	}
	if !reflect.DeepEqual(centroids, againCentroids) {
		t.Fatalf("centroids are not deterministic")
	}
}

func TestSphericalKMeansClampsKAndHandlesEmpty(t *testing.T) {
	vectors := [][]float32{
		{1, 0, 0},
		{0, 1, 0},
		{0, 0, 1},
		{1, 1, 0},
		{0, 1, 1},
	}
	assignments, centroids := SphericalKMeans(vectors, 10, 25, 3)
	if len(assignments) != len(vectors) {
		t.Fatalf("len(assignments) = %d, want %d", len(assignments), len(vectors))
	}
	if len(centroids) != len(vectors) {
		t.Fatalf("len(centroids) = %d, want %d (k must clamp to n)", len(centroids), len(vectors))
	}

	emptyAssignments, emptyCentroids := SphericalKMeans(nil, 3, 25, 3)
	if emptyAssignments != nil || emptyCentroids != nil {
		t.Fatalf("empty input returned (%v, %v), want (nil, nil)", emptyAssignments, emptyCentroids)
	}

	zeroAssignments, zeroCentroids := SphericalKMeans([][]float32{{0, 0}, {0, 0}}, 1, 25, 1)
	if len(zeroAssignments) != 2 || len(zeroCentroids) != 1 {
		t.Fatalf("zero-vector input returned assignments=%v centroids=%v", zeroAssignments, zeroCentroids)
	}
	for _, x := range zeroCentroids[0] {
		if math.IsNaN(float64(x)) {
			t.Fatalf("zero-vector centroid contains NaN")
		}
	}
}

func TestDiscoverTopicsPreservesExistingSlugsAndArchivesDead(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	base := time.Now().Add(-time.Hour)
	index := 0
	for g := 0; g < 3; g++ {
		for i := 0; i < 8; i++ {
			index++
			title := fmt.Sprintf("group %d article %d", g, i)
			articleID := topicSeedArticle(t, pool, feedID, index, title,
				"content for "+title, "", base.Add(-time.Duration(index)*time.Minute))
			topicSeedEmbedding(t, pool, articleID, topicTestModel, topicGroupVector(topicTestDims, g, int64(g*100+i)))
		}
	}

	var aiAgentsID int64
	if err := pool.WriteQueryRow(ctx,
		`INSERT INTO topics (slug, name, description) VALUES ('ai-agents', 'AI Agents', 'old description') RETURNING id`,
	).Scan(&aiAgentsID); err != nil {
		t.Fatalf("seed ai-agents: %v", err)
	}
	var deadTopicID int64
	if err := pool.WriteQueryRow(ctx,
		`INSERT INTO topics (slug, name, description) VALUES ('dead-topic', 'Dead Topic', 'nothing here') RETURNING id`,
	).Scan(&deadTopicID); err != nil {
		t.Fatalf("seed dead-topic: %v", err)
	}

	llm := &topicStubLLM{planJSON: `{
		"keep": [{"slug": "ai-agents", "name": "AI Agents", "description": "Agents, tools, and models", "cluster_indices": [0]}],
		"create": [{"slug": "photography-gear", "name": "Photography Gear", "description": "Cameras, lenses, and lighting", "cluster_indices": [1]}],
		"archive": ["dead-topic"]
	}`}
	mgr := NewTopicManager(pool, &topicStubDecider{scores: map[string]float64{}}, llm, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
		LLMModel:     "test-llm",
	})

	if err := mgr.DiscoverTopics(ctx, 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("llm calls = %d, want 1", llm.calls)
	}
	if llm.lastModel != "test-llm" {
		t.Fatalf("llm model = %q, want test-llm", llm.lastModel)
	}
	if !strings.Contains(llm.lastInstructions, "cluster_indices") {
		t.Fatalf("instructions do not mention cluster_indices: %q", llm.lastInstructions)
	}
	if !strings.Contains(llm.lastInput, "group 0 article 0") {
		t.Fatalf("input is missing representative titles: %q", llm.lastInput)
	}
	if !strings.Contains(llm.lastInput, "ai-agents") {
		t.Fatalf("input is missing existing active topics: %q", llm.lastInput)
	}
	if !strings.Contains(llm.lastInput, "dead-topic") {
		t.Fatalf("input is missing the still-active dead-topic that the plan archives: %q", llm.lastInput)
	}

	var (
		gotID          int64
		gotSlug        string
		gotName        string
		gotDescription string
		gotStatus      string
		gotDims        int
		gotModel       string
		gotCentroid    []byte
	)
	if err := pool.QueryRow(ctx,
		`SELECT id, slug, name, description, status,
		        coalesce(centroid_dims, -1), coalesce(embedding_model, ''), coalesce(centroid, x'')
		 FROM topics WHERE slug = 'ai-agents'`,
	).Scan(&gotID, &gotSlug, &gotName, &gotDescription, &gotStatus, &gotDims, &gotModel, &gotCentroid); err != nil {
		t.Fatalf("load ai-agents: %v", err)
	}
	if gotID != aiAgentsID {
		t.Fatalf("ai-agents id = %d, want stable id %d", gotID, aiAgentsID)
	}
	if gotSlug != "ai-agents" {
		t.Fatalf("ai-agents slug = %q, want ai-agents", gotSlug)
	}
	if gotStatus != "active" {
		t.Fatalf("ai-agents status = %q, want active", gotStatus)
	}
	if gotDims != topicTestDims || gotModel != topicTestModel {
		t.Fatalf("ai-agents centroid metadata = (%d, %q), want (%d, %q)", gotDims, gotModel, topicTestDims, topicTestModel)
	}
	if len(gotCentroid) == 0 {
		t.Fatalf("ai-agents centroid is NULL")
	}
	aiCentroid := topicTestParseVector(t, gotCentroid)
	topicTestRequireUnitNorm(t, "ai-agents centroid", aiCentroid)
	axis0 := make([]float32, topicTestDims)
	axis0[0] = 1
	if sim := topicCosine(aiCentroid, axis0); sim < 0.99 {
		t.Fatalf("ai-agents centroid cosine to cluster 0 axis = %v, want >= 0.99", sim)
	}

	if err := pool.QueryRow(ctx,
		`SELECT id, slug, name, description, status,
		        coalesce(centroid_dims, -1), coalesce(embedding_model, ''), coalesce(centroid, x'')
		 FROM topics WHERE slug = 'photography-gear'`,
	).Scan(&gotID, &gotSlug, &gotName, &gotDescription, &gotStatus, &gotDims, &gotModel, &gotCentroid); err != nil {
		t.Fatalf("load photography-gear: %v", err)
	}
	if gotStatus != "active" {
		t.Fatalf("photography-gear status = %q, want active", gotStatus)
	}
	if gotDims != topicTestDims || gotModel != topicTestModel {
		t.Fatalf("photography-gear centroid metadata = (%d, %q), want (%d, %q)", gotDims, gotModel, topicTestDims, topicTestModel)
	}
	if len(gotCentroid) == 0 {
		t.Fatalf("photography-gear centroid is NULL")
	}
	photoCentroid := topicTestParseVector(t, gotCentroid)
	topicTestRequireUnitNorm(t, "photography-gear centroid", photoCentroid)
	axis1 := make([]float32, topicTestDims)
	axis1[1] = 1
	if sim := topicCosine(photoCentroid, axis1); sim < 0.99 {
		t.Fatalf("photography-gear centroid cosine to cluster 1 axis = %v, want >= 0.99", sim)
	}

	if err := pool.QueryRow(ctx, `SELECT status FROM topics WHERE slug = 'dead-topic'`).Scan(&gotStatus); err != nil {
		t.Fatalf("load dead-topic: %v", err)
	}
	if gotStatus != "archived" {
		t.Fatalf("dead-topic status = %q, want archived", gotStatus)
	}
}

func TestDiscoverTopicsUsesResolvedPrompt(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	base := time.Now().Add(-time.Hour)
	index := 0
	for g := 0; g < 3; g++ {
		for i := 0; i < 8; i++ {
			index++
			title := fmt.Sprintf("group %d article %d", g, i)
			articleID := topicSeedArticle(t, pool, feedID, index, title,
				"content for "+title, "", base.Add(-time.Duration(index)*time.Minute))
			topicSeedEmbedding(t, pool, articleID, topicTestModel, topicGroupVector(topicTestDims, g, int64(g*100+i)))
		}
	}

	const custom = "CUSTOM TOPIC DISCOVERY INSTRUCTIONS."
	resolver := &storyPromptResolver{prompts: map[string]string{
		model.PromptTopicDiscover: custom,
	}}
	llm := &topicStubLLM{planJSON: `{"keep":[],"create":[],"archive":[]}`}
	mgr := NewTopicManager(pool, &topicStubDecider{scores: map[string]float64{}}, llm, TopicConfig{
		EmbedModel: topicTestModel,
		LLMModel:   "test-llm",
	}).WithPromptResolver(resolver)

	if err := mgr.DiscoverTopics(ctx, 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("llm calls = %d, want 1", llm.calls)
	}
	if llm.lastInstructions != custom {
		t.Fatalf("instructions = %q, want the resolved custom prompt", llm.lastInstructions)
	}
	if len(resolver.calls) != 1 || resolver.calls[0] != model.PromptTopicDiscover {
		t.Fatalf("resolver calls = %v, want [%s]", resolver.calls, model.PromptTopicDiscover)
	}
}

func TestDiscoverTopicsWithoutEmbeddingsIsNoOp(t *testing.T) {
	pool := db.NewTestDB(t)
	llm := &topicStubLLM{planJSON: `{"keep":[],"create":[],"archive":[]}`}
	mgr := NewTopicManager(pool, &topicStubDecider{scores: map[string]float64{}}, llm, TopicConfig{})
	if err := mgr.DiscoverTopics(context.Background(), 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}
	if llm.calls != 0 {
		t.Fatalf("llm calls = %d, want 0", llm.calls)
	}
}

func TestDiscoverTopicsNoSurvivingClustersSkipsLLM(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	// Three articles can never reach the n < 40 minimum cluster size of four.
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 3; i++ {
		title := fmt.Sprintf("tiny cluster article %d", i)
		articleID := topicSeedArticle(t, pool, feedID, i+1, title, "content", "",
			base.Add(-time.Duration(i)*time.Minute))
		topicSeedEmbedding(t, pool, articleID, topicTestModel, topicGroupVector(topicTestDims, 0, int64(i)))
	}

	llm := &topicStubLLM{planJSON: `{"keep":[],"create":[],"archive":[]}`}
	mgr := NewTopicManager(pool, &topicStubDecider{scores: map[string]float64{}}, llm, TopicConfig{
		EmbedModel: topicTestModel,
		LLMModel:   "test-llm",
	})
	if err := mgr.DiscoverTopics(ctx, 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}
	if llm.calls != 0 {
		t.Fatalf("llm calls = %d, want 0 when no cluster survives", llm.calls)
	}
}

func TestAssignArticleTopicsMultiLabelCapAtThree(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	articleID := topicSeedArticle(t, pool, feedID, 1, "Quantum cameras review",
		"A long article about quantum cameras and their lenses.", "", time.Now().Add(-time.Hour))
	articleVec := make([]float32, topicTestDims)
	articleVec[0] = 1
	topicSeedEmbedding(t, pool, articleID, topicTestModel, articleVec)

	slugs := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}
	scores := []float64{0.91, 0.82, 0.71, 0.68, 0.20, 0.10}
	scoresBySlug := make(map[string]float64, len(slugs))
	topicIDs := make(map[string]int64, len(slugs))
	for i, slug := range slugs {
		topicIDs[slug] = topicSeedTopic(t, pool, slug, "Topic "+slug, "description "+slug, "active")
		centroid := make([]float32, topicTestDims)
		centroid[0] = 1
		centroid[i+1] = 0.1 * float32(i+1)
		topicSetTopicCentroid(t, pool, topicIDs[slug], topicTestModel, centroid)
		scoresBySlug[slug] = scores[i]
	}

	unrelatedID := topicSeedTopic(t, pool, "unrelated", "Unrelated", "nothing in common", "active")
	unrelatedVec := make([]float32, topicTestDims)
	unrelatedVec[500] = 1
	topicSetTopicCentroid(t, pool, unrelatedID, topicTestModel, unrelatedVec)

	// Stale assignments: delta fails the threshold and must be replaced, while
	// alpha's old confidence must be overwritten by the decider's score.
	if _, err := pool.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES (?, ?, ?)`,
		articleID, topicIDs["delta"], float32(0.5)); err != nil {
		t.Fatalf("seed stale delta assignment: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES (?, ?, ?)`,
		articleID, topicIDs["alpha"], float32(0.1)); err != nil {
		t.Fatalf("seed stale alpha assignment: %v", err)
	}

	decider := &topicStubDecider{scores: scoresBySlug}
	mgr := NewTopicManager(pool, decider, &topicStubLLM{}, TopicConfig{
		EmbedModel:          topicTestModel,
		DeciderModel:        "test-decider",
		DecideThreshold:     0.65,
		MaxTopicsPerArticle: 3,
	})
	if err := mgr.AssignArticleTopics(ctx, articleID); err != nil {
		t.Fatalf("AssignArticleTopics: %v", err)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
	if decider.lastModel != "test-decider" {
		t.Fatalf("decider model = %q, want test-decider", decider.lastModel)
	}
	if len(decider.lastPrompts) != 6 {
		t.Fatalf("candidate prompts = %d, want 6: %v", len(decider.lastPrompts), decider.lastPrompts)
	}
	if _, ok := decider.lastPrompts["unrelated"]; ok {
		t.Fatalf("low-similarity unrelated topic was included in candidates: %v", decider.lastPrompts)
	}
	for _, slug := range slugs {
		if _, ok := decider.lastPrompts[slug]; !ok {
			t.Fatalf("candidate prompts missing %q: %v", slug, decider.lastPrompts)
		}
	}
	wantPrompt := "Does this article belong in topic Topic alpha (description alpha)?"
	if got := decider.lastPrompts["alpha"]; got != wantPrompt {
		t.Fatalf("alpha prompt = %q, want %q", got, wantPrompt)
	}
	if !strings.Contains(decider.lastState, "Quantum cameras review") {
		t.Fatalf("decider state is missing the article title: %q", decider.lastState)
	}
	if !strings.Contains(decider.lastState, "quantum cameras and their lenses") {
		t.Fatalf("decider state is missing the article excerpt: %q", decider.lastState)
	}

	rows, err := pool.Query(ctx,
		`SELECT t.slug, at.confidence
		 FROM article_topics at
		 JOIN topics t ON t.id = at.topic_id
		 WHERE at.article_id = ?
		 ORDER BY t.slug`, articleID)
	if err != nil {
		t.Fatalf("load article_topics: %v", err)
	}
	defer rows.Close()
	got := make(map[string]float64)
	for rows.Next() {
		var slug string
		var confidence float32
		if err := rows.Scan(&slug, &confidence); err != nil {
			t.Fatalf("scan article_topics: %v", err)
		}
		got[slug] = float64(confidence)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate article_topics: %v", err)
	}
	want := map[string]float64{"alpha": 0.91, "bravo": 0.82, "charlie": 0.71}
	if len(got) != len(want) {
		t.Fatalf("article_topics = %v, want %v", got, want)
	}
	for slug, wantConfidence := range want {
		gotConfidence, ok := got[slug]
		if !ok {
			t.Fatalf("article_topics missing %q: %v", slug, got)
		}
		if math.Abs(gotConfidence-wantConfidence) > 1e-5 {
			t.Fatalf("%s confidence = %v, want %v", slug, gotConfidence, wantConfidence)
		}
	}

	// An article with no embedding at all must be a no-op.
	noEmbeddingID := topicSeedArticle(t, pool, feedID, 2, "No embedding article",
		"content", "", time.Now().Add(-time.Hour))
	if err := mgr.AssignArticleTopics(ctx, noEmbeddingID); err != nil {
		t.Fatalf("AssignArticleTopics without embedding: %v", err)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls after no-embedding article = %d, want 1", decider.calls)
	}
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM article_topics WHERE article_id = ?`, noEmbeddingID).Scan(&count); err != nil {
		t.Fatalf("count assignments for no-embedding article: %v", err)
	}
	if count != 0 {
		t.Fatalf("no-embedding article has %d assignments, want 0", count)
	}
}

func TestAssignArticleTopicsClearsAssignmentsWhenNothingPasses(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	articleID := topicSeedArticle(t, pool, feedID, 1, "City council meeting",
		"Local politics and zoning news.", "", time.Now().Add(-time.Hour))
	articleVec := make([]float32, topicTestDims)
	articleVec[0] = 1
	topicSeedEmbedding(t, pool, articleID, topicTestModel, articleVec)

	topicID := topicSeedTopic(t, pool, "politics", "Politics", "government", "active")
	centroid := make([]float32, topicTestDims)
	centroid[0] = 1
	centroid[1] = 0.2
	topicSetTopicCentroid(t, pool, topicID, topicTestModel, centroid)

	if _, err := pool.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES (?, ?, ?)`,
		articleID, topicID, float32(0.9)); err != nil {
		t.Fatalf("seed assignment: %v", err)
	}

	decider := &topicStubDecider{scores: map[string]float64{"politics": 0.2}}
	mgr := NewTopicManager(pool, decider, &topicStubLLM{}, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
	})
	if err := mgr.AssignArticleTopics(ctx, articleID); err != nil {
		t.Fatalf("AssignArticleTopics: %v", err)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM article_topics WHERE article_id = ?`, articleID).Scan(&count); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if count != 0 {
		t.Fatalf("article has %d assignments, want 0 when nothing passes", count)
	}
}

func TestCustomTopicProtectedFromDiscoveryEvaluatedWithPromptAndBackfilled(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	feedID := topicSeedFeed(t, pool)

	// Seed enough recent embedded articles for DiscoverTopics + BackfillTopic.
	now := time.Now().UTC()
	var matchArticleID, otherArticleID int64
	for i := 0; i < 8; i++ {
		title := fmt.Sprintf("Split keyboard build %d", i)
		body := "Ergonomic split mechanical keyboard with QMK firmware."
		if i%2 == 1 {
			title = fmt.Sprintf("Quarterly earnings report %d", i)
			body = "Corporate revenue and guidance for the quarter."
		}
		id := topicSeedArticle(t, pool, feedID, i+1, title, body, "", now.Add(-time.Duration(i+1)*time.Hour))
		vec := make([]float32, topicTestDims)
		vec[i%2] = 1
		topicSeedEmbedding(t, pool, id, topicTestModel, vec)
		if i == 0 {
			matchArticleID = id
		}
		if i == 1 {
			otherArticleID = id
		}
	}

	// Insert a manual custom topic with no centroid and an explicit prompt.
	var customID int64
	const customPrompt = "Split ergonomic mechanical keyboards, QMK/ZMK firmware, and DIY keyboard builds."
	if err := pool.WriteQueryRow(ctx, `
		INSERT INTO topics (slug, name, description, source, prompt, status)
		VALUES ('keyboards', 'Keyboards', ?, 'manual', ?, 'active')
		RETURNING id`, customPrompt, customPrompt).Scan(&customID); err != nil {
		t.Fatalf("seed custom topic: %v", err)
	}
	topicSeedTopic(t, pool, "markets", "Markets", "Markets and trading", "active")
	topicSeedTopic(t, pool, "old", "Old", "Past events", "archived")

	// DiscoverTopics tries to archive and overwrite 'keyboards', which must be ignored
	// because source = 'manual'.
	llm := &topicStubLLM{
		planJSON: `{
			"keep": [],
			"create": [
				{"slug": "keyboards", "name": "Hijacked", "description": "bad", "cluster_indices": [0]},
				{"slug": "finance", "name": "Finance", "description": "earnings", "cluster_indices": [1]}
			],
			"archive": ["keyboards"]
		}`,
	}
	mgr := NewTopicManager(pool, &topicStubDecider{}, llm, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
		LLMModel:     "test-llm",
	})
	if err := mgr.DiscoverTopics(ctx, 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}

	// Discovery needs the scope of custom topics to avoid suggesting duplicates.
	var input struct {
		ExistingTopics []map[string]string `json:"existing_topics"`
	}
	if err := json.Unmarshal([]byte(llm.lastInput), &input); err != nil {
		t.Fatalf("decode discovery input: %v", err)
	}
	wantTopics := []map[string]string{
		{"slug": "keyboards", "name": "Keyboards", "description": customPrompt, "source": "manual"},
		{"slug": "markets", "name": "Markets", "description": "Markets and trading", "source": "auto"},
	}
	if !reflect.DeepEqual(input.ExistingTopics, wantTopics) {
		t.Fatalf("existing_topics = %#v, want %#v", input.ExistingTopics, wantTopics)
	}

	var name, status, source, prompt string
	if err := pool.QueryRow(ctx,
		`SELECT name, status, source, prompt FROM topics WHERE id = ?`, customID).
		Scan(&name, &status, &source, &prompt); err != nil {
		t.Fatalf("reload custom topic: %v", err)
	}
	if name != "Keyboards" || status != "active" || source != "manual" || prompt != customPrompt {
		t.Fatalf("custom topic mutated by discovery: name=%q status=%q source=%q prompt=%q", name, status, source, prompt)
	}

	// AssignArticleTopics must include the manual custom topic (even without a
	// centroid), pass its prompt to the decider, and preserve it even when auto
	// topics already fill MaxTopicsPerArticle.
	autoIDs := make([]int64, 3)
	for i := 0; i < 3; i++ {
		slug := fmt.Sprintf("auto-%d", i)
		id := topicSeedTopic(t, pool, slug, fmt.Sprintf("Auto %d", i), "auto desc", "active")
		vec := make([]float32, topicTestDims)
		vec[0] = 1
		topicSetTopicCentroid(t, pool, id, topicTestModel, vec)
		autoIDs[i] = id
	}

	decider := &topicStubDecider{
		scores: map[string]float64{
			"auto-0":    0.95,
			"auto-1":    0.94,
			"auto-2":    0.93,
			"keyboards": 0.80,
		},
	}
	mgr = NewTopicManager(pool, decider, llm, TopicConfig{
		EmbedModel:          topicTestModel,
		DeciderModel:        "test-decider",
		LLMModel:            "test-llm",
		MaxTopicsPerArticle: 3,
	})
	if err := mgr.AssignArticleTopics(ctx, matchArticleID); err != nil {
		t.Fatalf("AssignArticleTopics: %v", err)
	}
	if !strings.Contains(decider.lastPrompts["keyboards"], customPrompt) {
		t.Fatalf("decider prompt for custom topic = %q, want prompt containing %q", decider.lastPrompts["keyboards"], customPrompt)
	}

	var assignedCustom bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM article_topics WHERE article_id = ? AND topic_id = ?)`,
		matchArticleID, customID).Scan(&assignedCustom); err != nil {
		t.Fatalf("check custom topic assignment: %v", err)
	}
	if !assignedCustom {
		t.Fatal("custom topic was crowded out by MaxTopicsPerArticle auto cap")
	}

	// Seed a stale assignment on otherArticleID and verify BackfillTopic removes
	// non-matching rows while attaching matching articles.
	if _, err := pool.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES (?, ?, 0.9)`,
		otherArticleID, customID); err != nil {
		t.Fatalf("seed stale custom assignment: %v", err)
	}

	backfillDecider := &topicFuncDecider{
		fn: func(state string, prompts map[string]string) map[string]float64 {
			if strings.Contains(state, "Split keyboard build") {
				return map[string]float64{"keyboards": 0.92}
			}
			return map[string]float64{"keyboards": 0.12}
		},
	}
	backfillMgr := NewTopicManager(pool, backfillDecider, llm, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
	})
	matched, err := backfillMgr.BackfillTopic(ctx, customID, 14)
	if err != nil {
		t.Fatalf("BackfillTopic: %v", err)
	}
	if matched != 4 {
		t.Fatalf("BackfillTopic matched = %d, want 4", matched)
	}

	var staleStillPresent bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM article_topics WHERE article_id = ? AND topic_id = ?)`,
		otherArticleID, customID).Scan(&staleStillPresent); err != nil {
		t.Fatalf("check stale removal: %v", err)
	}
	if staleStillPresent {
		t.Fatal("BackfillTopic left stale non-matching article attached")
	}
}

type topicFuncDecider struct {
	fn func(state string, prompts map[string]string) map[string]float64
}

func (d *topicFuncDecider) Decide(_ context.Context, _ string, state string, prompts map[string]string) (map[string]float64, error) {
	return d.fn(state, prompts), nil
}

type topicStubEmbedder struct {
	vec []float32
}

func (e *topicStubEmbedder) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = e.vec
	}
	return out, nil
}

func TestTopicManagerPreviewTopicSemanticAndReadOnly(t *testing.T) {
	ctx := context.Background()
	pool := db.NewTestDB(t)
	feedID := topicSeedFeed(t, pool)

	now := time.Now().UTC()
	// Seed a niche matching article from 8 days ago with embedding along dim 0,
	// plus 55 newer unrelated articles along dim 1 so pure recency-only top-50
	// would miss the older matching post unless vector semantic recall works.
	matchVec := make([]float32, topicTestDims)
	matchVec[0] = 1
	otherVec := make([]float32, topicTestDims)
	otherVec[1] = 1

	var matchID int64
	if err := pool.WriteQueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, title, content_text, published_at)
		VALUES (?, 'match-old', 'https://preview.example/keeb', 'Custom QMK Split Keyboard Build', 'Building a wireless ZMK split ergonomic keyboard.', ?)
		RETURNING id`, feedID, db.FormatTime(now.Add(-8*24*time.Hour))).Scan(&matchID); err != nil {
		t.Fatalf("insert match article: %v", err)
	}
	topicSeedEmbedding(t, pool, matchID, topicTestModel, matchVec)

	for i := 0; i < 55; i++ {
		var id int64
		if err := pool.WriteQueryRow(ctx, `
			INSERT INTO articles (feed_id, guid, url, title, content_text, published_at)
			VALUES (?, ?, ?, ?, 'General cooking recipes and kitchen tips.', ?)
			RETURNING id`,
			feedID,
			fmt.Sprintf("other-%d", i),
			fmt.Sprintf("https://preview.example/other-%d", i),
			fmt.Sprintf("Cooking Recipe %d", i),
			db.FormatTime(now.Add(-time.Duration(i+1)*time.Minute)),
		).Scan(&id); err != nil {
			t.Fatalf("insert unrelated article %d: %v", i, err)
		}
		topicSeedEmbedding(t, pool, id, topicTestModel, otherVec)
	}

	var (
		seenMu       sync.Mutex
		seenQuestion string
	)
	decider := &topicFuncDecider{
		fn: func(state string, prompts map[string]string) map[string]float64 {
			for k, q := range prompts {
				seenMu.Lock()
				seenQuestion = q
				seenMu.Unlock()
				if strings.Contains(state, "QMK Split Keyboard") {
					return map[string]float64{k: 0.91}
				}
				return map[string]float64{k: 0.08}
			}
			return map[string]float64{}
		},
	}

	mgr := NewTopicManager(pool, decider, &topicStubLLM{}, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
	}).WithEmbedder(&topicStubEmbedder{vec: matchVec})

	preview, err := mgr.PreviewTopic(ctx, "Mechanical Keyboards", "Split ergonomic keyboards, QMK, and ZMK firmware.", 14)
	if err != nil {
		t.Fatalf("PreviewTopic: %v", err)
	}
	if !strings.Contains(seenQuestion, "Split ergonomic keyboards, QMK, and ZMK firmware.") {
		t.Fatalf("decider question = %q, want custom prompt", seenQuestion)
	}
	if preview.TotalRecent != 56 {
		t.Fatalf("TotalRecent = %d, want 56", preview.TotalRecent)
	}
	if preview.ScannedCount == 0 || preview.ScannedCount > 50 {
		t.Fatalf("ScannedCount = %d, want 1..50", preview.ScannedCount)
	}
	if len(preview.Matches) != 1 || preview.Matches[0].ID != matchID {
		t.Fatalf("Matches = %+v, want only matchID=%d", preview.Matches, matchID)
	}
	if preview.Matches[0].FeedTitle == "" || preview.Matches[0].Confidence < 0.90 {
		t.Fatalf("match metadata incomplete: %+v", preview.Matches[0])
	}

	// Preview must be strictly read-only (0 topics persisted).
	var topicCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM topics`).Scan(&topicCount); err != nil {
		t.Fatalf("count topics: %v", err)
	}
	if topicCount != 0 {
		t.Fatalf("topics count after preview = %d, want 0", topicCount)
	}
}

// TestTopicManagerExcludesManualFeedFromDiscovery proves manual read-it-later
// articles never enter the recent-article set that topic discovery clusters.
func TestTopicManagerExcludesManualFeedFromDiscovery(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	rssFeed := topicSeedFeed(t, pool)
	manualFeed := clusteringTestManualFeed(t, pool)
	now := time.Now().UTC()

	for i := 0; i < 8; i++ {
		id := topicSeedArticle(t, pool, rssFeed, i+1,
			fmt.Sprintf("RSS topic article %d", i),
			"RSS topic article body.", "",
			now.Add(-time.Duration(i+1)*time.Hour))
		vec := make([]float32, topicTestDims)
		vec[i%2] = 1
		topicSeedEmbedding(t, pool, id, topicTestModel, vec)
	}
	manualID := topicSeedArticle(t, pool, manualFeed, 900,
		"MANUAL SAVED LONGFORM",
		"Saved read-it-later body.", "",
		now.Add(-30*time.Minute))
	manualVec := make([]float32, topicTestDims)
	manualVec[0] = 1
	topicSeedEmbedding(t, pool, manualID, topicTestModel, manualVec)

	llm := &topicStubLLM{planJSON: `{"keep":[],"create":[],"archive":[]}`}
	mgr := NewTopicManager(pool, &topicStubDecider{}, llm, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
		LLMModel:     "test-llm",
	})

	loaded, err := mgr.topicLoadRecentArticles(ctx, topicTestModel, 30)
	if err != nil {
		t.Fatalf("topicLoadRecentArticles: %v", err)
	}
	if len(loaded) != 8 {
		t.Fatalf("loaded %d discovery articles, want 8", len(loaded))
	}
	for _, article := range loaded {
		if article.ID == manualID {
			t.Fatalf("discovery loader included manual article %d", manualID)
		}
	}

	if err := mgr.DiscoverTopics(ctx, 30); err != nil {
		t.Fatalf("DiscoverTopics: %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("discovery LLM calls = %d, want 1", llm.calls)
	}
	if strings.Contains(llm.lastInput, "MANUAL SAVED LONGFORM") {
		t.Fatalf("discovery LLM input contains the manual article: %s", llm.lastInput)
	}
}

// TestTopicManagerBackfillTopicExcludesManualFeed proves BackfillTopic never
// scores or assigns a manual read-it-later article.
func TestTopicManagerBackfillTopicExcludesManualFeed(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	rssFeed := topicSeedFeed(t, pool)
	manualFeed := clusteringTestManualFeed(t, pool)
	now := time.Now().UTC()

	topicID := topicSeedTopic(t, pool, "manual-exclusion", "Manual Exclusion", "Saved longreads", "active")
	manualID := topicSeedArticle(t, pool, manualFeed, 901,
		"MANUAL SAVED BOOKMARK",
		"Saved read-it-later body.", "",
		now.Add(-time.Hour))
	rssID := topicSeedArticle(t, pool, rssFeed, 902,
		"RSS article",
		"RSS article body.", "",
		now.Add(-2*time.Hour))
	vec := make([]float32, topicTestDims)
	vec[0] = 1
	topicSeedEmbedding(t, pool, manualID, topicTestModel, vec)
	topicSeedEmbedding(t, pool, rssID, topicTestModel, vec)

	decider := &topicFuncDecider{
		fn: func(state string, prompts map[string]string) map[string]float64 {
			if strings.Contains(state, "MANUAL SAVED BOOKMARK") {
				return map[string]float64{"manual-exclusion": 0.99}
			}
			return map[string]float64{"manual-exclusion": 0.01}
		},
	}
	mgr := NewTopicManager(pool, decider, &topicStubLLM{}, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
	})

	matched, err := mgr.BackfillTopic(ctx, topicID, 14)
	if err != nil {
		t.Fatalf("BackfillTopic: %v", err)
	}
	if matched != 0 {
		t.Fatalf("BackfillTopic matched = %d, want 0", matched)
	}
	var assigned bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM article_topics WHERE article_id = ? AND topic_id = ?)`,
		manualID, topicID).Scan(&assigned); err != nil {
		t.Fatalf("check manual topic assignment: %v", err)
	}
	if assigned {
		t.Fatal("BackfillTopic assigned a manual read-it-later article")
	}
}

// TestTopicManagerPreviewTopicExcludesManualFeed proves custom-topic previews
// never score a manual read-it-later article as a candidate.
func TestTopicManagerPreviewTopicExcludesManualFeed(t *testing.T) {
	pool := db.NewTestDB(t)
	ctx := context.Background()
	rssFeed := topicSeedFeed(t, pool)
	manualFeed := clusteringTestManualFeed(t, pool)
	now := time.Now().UTC()

	manualID := topicSeedArticle(t, pool, manualFeed, 903,
		"MANUAL SAVED PREVIEW",
		"Saved read-it-later body.", "",
		now.Add(-time.Hour))
	topicSeedArticle(t, pool, rssFeed, 904,
		"RSS preview article",
		"RSS preview body.", "",
		now.Add(-2*time.Hour))
	vec := make([]float32, topicTestDims)
	vec[0] = 1
	topicSeedEmbedding(t, pool, manualID, topicTestModel, vec)

	var (
		mu        sync.Mutex
		sawManual bool
	)
	decider := &topicFuncDecider{
		fn: func(state string, prompts map[string]string) map[string]float64 {
			mu.Lock()
			if strings.Contains(state, "MANUAL SAVED PREVIEW") {
				sawManual = true
			}
			mu.Unlock()
			if strings.Contains(state, "MANUAL SAVED PREVIEW") {
				return map[string]float64{"preview": 0.99}
			}
			return map[string]float64{"preview": 0.01}
		},
	}
	mgr := NewTopicManager(pool, decider, &topicStubLLM{}, TopicConfig{
		EmbedModel:   topicTestModel,
		DeciderModel: "test-decider",
	}).WithEmbedder(&topicStubEmbedder{vec: vec})

	preview, err := mgr.PreviewTopic(ctx, "Saved Longreads", "Long saved read-it-later bookmarks.", 14)
	if err != nil {
		t.Fatalf("PreviewTopic: %v", err)
	}
	mu.Lock()
	manualScored := sawManual
	mu.Unlock()
	if manualScored {
		t.Fatal("PreviewTopic scored a manual read-it-later article")
	}
	if len(preview.Matches) != 0 {
		t.Fatalf("preview matches = %+v, want none", preview.Matches)
	}
	if preview.TotalRecent != 1 {
		t.Fatalf("TotalRecent = %d, want 1 (manual feed articles must not count)", preview.TotalRecent)
	}
}
