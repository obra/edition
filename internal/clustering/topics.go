package clustering

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

const (
	topicDefaultDecideThreshold     = 0.65
	topicDefaultMaxTopicsPerArticle = 3
	topicDefaultLookbackDays        = 30
	topicDefaultBackfillDays        = 14
	topicBackfillArticleLimit       = 500
	topicBackfillWorkers            = 6
	topicPreviewSemanticLimit       = 40
	topicPreviewRecentLimit         = 15
	topicPreviewMaxCandidates       = 50
	topicPreviewMaxMatches          = 25
	topicPreviewWorkers             = 10
	topicPreviewSnippetLimit        = 220
	topicDiscoveryArticleLimit      = 5000
	topicRepresentativeTitleLimit   = 10
	topicCandidateLimit             = 6
	topicCandidateSimilarityFloor   = 0.35
	topicExcerptLimit               = 500
)

// TopicConfig configures topic discovery and per-article topic assignment.
type TopicConfig struct {
	EmbedModel          string
	DeciderModel        string
	LLMModel            string
	DecideThreshold     float64
	MaxTopicsPerArticle int
}

// TopicManager discovers high-level topics from article embeddings and
// assigns articles to the topics that describe them.
type TopicManager struct {
	pool     db.DB
	embedder model.Embedder
	decider  model.Decider
	llm      model.TextGenerator
	cfg      TopicConfig
}

// NewTopicManager builds a TopicManager, applying default thresholds for
// fields left at their zero values.
func NewTopicManager(pool db.DB, decider model.Decider, llm model.TextGenerator, cfg TopicConfig) *TopicManager {
	if cfg.DecideThreshold == 0 {
		cfg.DecideThreshold = topicDefaultDecideThreshold
	}
	if cfg.MaxTopicsPerArticle <= 0 {
		cfg.MaxTopicsPerArticle = topicDefaultMaxTopicsPerArticle
	}
	return &TopicManager{pool: pool, decider: decider, llm: llm, cfg: cfg}
}

// WithEmbedder attaches an Embedder used by PreviewTopic for semantic candidate
// recall across the lookback window.
func (m *TopicManager) WithEmbedder(embedder model.Embedder) *TopicManager {
	m.embedder = embedder
	return m
}

const topicDiscoverInstructions = `You maintain the sidebar topic feeds for a personal RSS reader.
You are given raw clusters of recent articles (each with an index, size, article ids, and up to ten recent titles) and the current active topics.
Return a single JSON object with three arrays: "keep", "create", and "archive".
- "keep" lists existing active topics that still describe a recurring theme in the clusters. Keep existing slugs stable. For each keep entry set "slug", "name", "description", and "cluster_indices" referencing the numeric indexes of the clusters that belong to the topic.
- "create" lists only genuinely new recurring themes that no existing active topic covers. Use the same fields as keep entries.
- "archive" lists the slugs of existing topics that no longer match any significant cluster.
Every cluster index must be copied exactly from the "index" field in the input. Do not repeat a slug between keep and create. Prefer keeping stable existing topics over renaming or replacing them. Only create a topic when a cluster clearly represents a distinct recurring theme, not when it is a one-off story.`

// topicLoadedArticle is one recent article embedding used for discovery.
type topicLoadedArticle struct {
	ID     int64
	Title  string
	Vector []float32
}

// topicRawCluster is one surviving k-means cluster before the LLM names it.
type topicRawCluster struct {
	ArticleIDs   []int64
	Titles       []string
	Vectors      [][]float32
	MinArticleID int64
}

// topicExistingTopic is an active topic shown to the discovery LLM.
type topicExistingTopic struct {
	Slug        string
	Name        string
	Description string
}

// topicClusterPayload is the JSON shape for one raw cluster in the LLM input.
type topicClusterPayload struct {
	Index      int      `json:"index"`
	Size       int      `json:"size"`
	ArticleIDs []int64  `json:"article_ids"`
	Titles     []string `json:"titles"`
}

// topicExistingPayload is the JSON shape for one active topic in the LLM input.
type topicExistingPayload struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// topicDiscoveryInput is the full JSON body passed to the discovery LLM.
type topicDiscoveryInput struct {
	Clusters       []topicClusterPayload  `json:"clusters"`
	ExistingTopics []topicExistingPayload `json:"existing_topics"`
}

// topicPlanEntry is one keep or create instruction from the discovery LLM.
type topicPlanEntry struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	ClusterIndices []int  `json:"cluster_indices"`
}

// topicPlan is the discovery LLM's complete maintenance plan.
type topicPlan struct {
	Keep    []topicPlanEntry `json:"keep"`
	Create  []topicPlanEntry `json:"create"`
	Archive []string         `json:"archive"`
}

// DiscoverTopics clusters recent article embeddings and asks the LLM to
// maintain the set of active topics from the discovered raw clusters.
func (m *TopicManager) DiscoverTopics(ctx context.Context, lookbackDays int) error {
	if lookbackDays <= 0 {
		lookbackDays = topicDefaultLookbackDays
	}

	modelName := m.cfg.EmbedModel
	if modelName == "" {
		err := m.pool.QueryRow(ctx,
			`SELECT model FROM article_embeddings ORDER BY created_at DESC, article_id DESC LIMIT 1`,
		).Scan(&modelName)
		if errors.Is(err, db.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("resolve discovery embedding model: %w", err)
		}
	}

	articles, err := m.topicLoadRecentArticles(ctx, modelName, lookbackDays)
	if err != nil {
		return err
	}
	n := len(articles)
	if n == 0 {
		return nil
	}

	var k, minClusterSize int
	if n < 40 {
		k = n / 8
		if k < 2 {
			k = 2
		}
		minClusterSize = 4
	} else {
		k = topicClampInt(n/60, 8, 20)
		minClusterSize = 8
	}
	if k > n {
		k = n
	}

	vectors := make([][]float32, n)
	for i := range articles {
		vectors[i] = articles[i].Vector
	}
	assignments, _ := SphericalKMeans(vectors, k, 25, 42)

	raw := make([]topicRawCluster, k)
	for i := range raw {
		raw[i].MinArticleID = 0
	}
	for i, assignment := range assignments {
		if assignment < 0 || assignment >= k {
			continue
		}
		cluster := &raw[assignment]
		cluster.ArticleIDs = append(cluster.ArticleIDs, articles[i].ID)
		cluster.Vectors = append(cluster.Vectors, articles[i].Vector)
		if len(cluster.Titles) < topicRepresentativeTitleLimit {
			cluster.Titles = append(cluster.Titles, articles[i].Title)
		}
		if cluster.MinArticleID == 0 || articles[i].ID < cluster.MinArticleID {
			cluster.MinArticleID = articles[i].ID
		}
	}

	survivors := make([]topicRawCluster, 0, k)
	for i := range raw {
		if len(raw[i].ArticleIDs) >= minClusterSize {
			survivors = append(survivors, raw[i])
		}
	}
	if len(survivors) == 0 {
		return nil
	}
	sort.Slice(survivors, func(i, j int) bool {
		if len(survivors[i].ArticleIDs) != len(survivors[j].ArticleIDs) {
			return len(survivors[i].ArticleIDs) > len(survivors[j].ArticleIDs)
		}
		return survivors[i].MinArticleID < survivors[j].MinArticleID
	})

	existing, err := m.topicLoadActiveTopics(ctx)
	if err != nil {
		return err
	}

	input := topicDiscoveryInput{
		Clusters:       make([]topicClusterPayload, len(survivors)),
		ExistingTopics: make([]topicExistingPayload, len(existing)),
	}
	for i := range survivors {
		input.Clusters[i] = topicClusterPayload{
			Index:      i,
			Size:       len(survivors[i].ArticleIDs),
			ArticleIDs: survivors[i].ArticleIDs,
			Titles:     survivors[i].Titles,
		}
	}
	for i := range existing {
		input.ExistingTopics[i] = topicExistingPayload{
			Slug:        existing[i].Slug,
			Name:        existing[i].Name,
			Description: existing[i].Description,
		}
	}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode topic discovery input: %w", err)
	}

	var plan topicPlan
	if err := m.llm.GenerateJSON(ctx, m.cfg.LLMModel, topicDiscoverInstructions, string(inputJSON), &plan); err != nil {
		return fmt.Errorf("generate topic plan: %w", err)
	}
	return m.topicApplyPlan(ctx, modelName, survivors, plan)
}

// topicLoadRecentArticles loads up to 5000 embeddings for modelName, newest
// article first. Rows whose dims disagree with the newest row are skipped so
// mixed-dimension data cannot break clustering.
func (m *TopicManager) topicLoadRecentArticles(ctx context.Context, modelName string, lookbackDays int) ([]topicLoadedArticle, error) {
	rows, err := m.pool.Query(ctx,
		`SELECT e.article_id, a.title, e.dims, e.embedding
		 FROM article_embeddings e
		 JOIN articles a ON a.id = e.article_id
		 WHERE e.model = $1
		   AND a.published_at >= $2
		 ORDER BY a.published_at DESC, e.article_id DESC
		 LIMIT $3`,
		modelName, lookbackStart(lookbackDays), topicDiscoveryArticleLimit)
	if err != nil {
		return nil, fmt.Errorf("load recent article embeddings: %w", err)
	}
	defer rows.Close()

	var articles []topicLoadedArticle
	dims := 0
	for rows.Next() {
		var (
			articleID int64
			title     string
			rowDims   int
			vector    db.Vector
		)
		if err := rows.Scan(&articleID, &title, &rowDims, &vector); err != nil {
			return nil, fmt.Errorf("scan article embedding: %w", err)
		}
		if dims == 0 {
			dims = rowDims
		} else if rowDims != dims {
			continue
		}
		articles = append(articles, topicLoadedArticle{
			ID:     articleID,
			Title:  title,
			Vector: vector.Slice(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent article embeddings: %w", err)
	}
	return articles, nil
}

func (m *TopicManager) topicLoadActiveTopics(ctx context.Context) ([]topicExistingTopic, error) {
	rows, err := m.pool.Query(ctx,
		`SELECT slug, name, description FROM topics WHERE status = 'active' AND source = 'auto' ORDER BY slug`)
	if err != nil {
		return nil, fmt.Errorf("load active topics: %w", err)
	}
	defer rows.Close()

	var topics []topicExistingTopic
	for rows.Next() {
		var topic topicExistingTopic
		if err := rows.Scan(&topic.Slug, &topic.Name, &topic.Description); err != nil {
			return nil, fmt.Errorf("scan active topic: %w", err)
		}
		topics = append(topics, topic)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active topics: %w", err)
	}
	return topics, nil
}

// topicApplyPlan archives requested slugs and upserts every keep/create entry
// in one transaction. It preserves existing ids and slugs.
func (m *TopicManager) topicApplyPlan(ctx context.Context, modelName string, clusters []topicRawCluster, plan topicPlan) error {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin topic plan transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if len(plan.Archive) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE topics SET status = 'archived', updated_at = now()
			 WHERE `+tx.Dialect().InArray("slug", "$1")+` AND source = 'auto'`,
			plan.Archive); err != nil {
			return fmt.Errorf("archive topics: %w", err)
		}
	}

	entries := make([]topicPlanEntry, 0, len(plan.Keep)+len(plan.Create))
	entries = append(entries, plan.Keep...)
	entries = append(entries, plan.Create...)
	for _, entry := range entries {
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" {
			continue
		}
		centroid, dims := topicCentroidForClusters(clusters, entry.ClusterIndices)
		if len(centroid) == 0 {
			if _, err := tx.Exec(ctx,
				`INSERT INTO topics (slug, name, description, source)
				 VALUES ($1, $2, $3, 'auto')
				 ON CONFLICT (slug) DO UPDATE SET
				     name = EXCLUDED.name,
				     description = EXCLUDED.description,
				     updated_at = now()
				 WHERE topics.source = 'auto'`,
				slug, entry.Name, entry.Description); err != nil {
				return fmt.Errorf("upsert topic %q without centroid: %w", slug, err)
			}
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO topics (slug, name, description, source, embedding_model, centroid_dims, centroid)
			 VALUES ($1, $2, $3, 'auto', $4, $5, $6)
			 ON CONFLICT (slug) DO UPDATE SET
			     name = EXCLUDED.name,
			     description = EXCLUDED.description,
			     embedding_model = EXCLUDED.embedding_model,
			     centroid_dims = EXCLUDED.centroid_dims,
			     centroid = EXCLUDED.centroid,
			     updated_at = now()
			 WHERE topics.source = 'auto'`,
			slug, entry.Name, entry.Description, modelName, dims, db.NewVector(centroid)); err != nil {
			return fmt.Errorf("upsert topic %q: %w", slug, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit topic plan: %w", err)
	}
	return nil
}

// topicCentroidForClusters returns the normalized mean of every vector in the
// listed raw clusters. Out-of-range and duplicate indexes are ignored. It
// returns nil when no usable vectors remain.
func topicCentroidForClusters(clusters []topicRawCluster, indices []int) ([]float32, int) {
	seen := make(map[int]struct{}, len(indices))
	var sum []float64
	count := 0
	for _, index := range indices {
		if index < 0 || index >= len(clusters) {
			continue
		}
		if _, duplicate := seen[index]; duplicate {
			continue
		}
		seen[index] = struct{}{}
		for _, vector := range clusters[index].Vectors {
			if sum == nil {
				sum = make([]float64, len(vector))
			}
			if len(vector) != len(sum) {
				continue
			}
			for d, x := range vector {
				sum[d] += float64(x)
			}
			count++
		}
	}
	if sum == nil || count == 0 {
		return nil, 0
	}
	mean := make([]float32, len(sum))
	for d := range sum {
		mean[d] = float32(sum[d] / float64(count))
	}
	if topicNorm(mean) == 0 {
		return nil, 0
	}
	topicNormalize(mean)
	return mean, len(mean)
}

// topicCandidate is one active topic considered for an article.
type topicCandidate struct {
	ID          int64
	Slug        string
	Name        string
	Description string
	Source      string
	Prompt      string
	Similarity  float64
}

func (c topicCandidate) criteria() string {
	if trimmed := strings.TrimSpace(c.Prompt); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(c.Description)
}

func (c topicCandidate) question() string {
	if c.Source == "manual" {
		return fmt.Sprintf("Does this article match the custom topic %q defined as: %s", c.Name, c.criteria())
	}
	return fmt.Sprintf("Does this article belong in topic %s (%s)?", c.Name, c.Description)
}

func (m *TopicManager) topicLoadCandidates(ctx context.Context, articleVector []float32) ([]topicCandidate, error) {
	var autoCandidates []topicCandidate
	if len(articleVector) > 0 {
		rows, err := m.pool.Query(ctx,
			`SELECT id, slug, name, description, centroid
			 FROM topics
			 WHERE status = 'active'
			   AND source = 'auto'
			   AND embedding_model = $1
			   AND centroid_dims = $2
			   AND centroid IS NOT NULL
			 ORDER BY slug`,
			m.cfg.EmbedModel, len(articleVector))
		if err != nil {
			return nil, fmt.Errorf("load auto topic candidates: %w", err)
		}
		defer rows.Close()

		var allAuto []topicCandidate
		for rows.Next() {
			var (
				candidate topicCandidate
				centroid  db.Vector
			)
			if err := rows.Scan(&candidate.ID, &candidate.Slug, &candidate.Name, &candidate.Description, &centroid); err != nil {
				return nil, fmt.Errorf("scan auto topic candidate: %w", err)
			}
			candidate.Source = "auto"
			candidate.Similarity = topicCosine(articleVector, centroid.Slice())
			allAuto = append(allAuto, candidate)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate auto topic candidates: %w", err)
		}

		if len(allAuto) > 0 {
			sort.Slice(allAuto, func(i, j int) bool { return topicCandidateLess(allAuto[i], allAuto[j]) })
			limit := topicCandidateLimit
			if limit > len(allAuto) {
				limit = len(allAuto)
			}
			autoCandidates = append(autoCandidates, allAuto[:limit]...)
			for _, candidate := range allAuto[limit:] {
				if candidate.Similarity < topicCandidateSimilarityFloor {
					continue
				}
				autoCandidates = append(autoCandidates, candidate)
			}
			sort.Slice(autoCandidates, func(i, j int) bool { return topicCandidateLess(autoCandidates[i], autoCandidates[j]) })
		}
	}

	// Always include every active user-defined topic so custom prompts never get
	// dropped by vector similarity cutoffs or missing centroids.
	manualRows, err := m.pool.Query(ctx,
		`SELECT id, slug, name, description, prompt
		 FROM topics
		 WHERE status = 'active' AND source = 'manual'
		 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("load manual topic candidates: %w", err)
	}
	defer manualRows.Close()

	var manualCandidates []topicCandidate
	for manualRows.Next() {
		var candidate topicCandidate
		if err := manualRows.Scan(&candidate.ID, &candidate.Slug, &candidate.Name, &candidate.Description, &candidate.Prompt); err != nil {
			return nil, fmt.Errorf("scan manual topic candidate: %w", err)
		}
		candidate.Source = "manual"
		manualCandidates = append(manualCandidates, candidate)
	}
	if err := manualRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate manual topic candidates: %w", err)
	}

	candidates := make([]topicCandidate, 0, len(autoCandidates)+len(manualCandidates))
	candidates = append(candidates, autoCandidates...)
	candidates = append(candidates, manualCandidates...)
	return candidates, nil
}

func topicCandidateLess(a, b topicCandidate) bool {
	if a.Similarity != b.Similarity {
		return a.Similarity > b.Similarity
	}
	return a.Slug < b.Slug
}

// topicAssignment is one topic selected for an article.
type topicAssignment struct {
	TopicID    int64
	Slug       string
	Confidence float64
}

func topicSelectAssignments(candidates []topicCandidate, scores map[string]float64, threshold float64, maxTopics int) []topicAssignment {
	var autoPassing, manualPassing []topicAssignment
	for _, candidate := range candidates {
		score := scores[candidate.Slug]
		if score < threshold {
			continue
		}
		assignment := topicAssignment{
			TopicID:    candidate.ID,
			Slug:       candidate.Slug,
			Confidence: score,
		}
		if candidate.Source == "manual" {
			manualPassing = append(manualPassing, assignment)
		} else {
			autoPassing = append(autoPassing, assignment)
		}
	}
	sortAssignments := func(list []topicAssignment) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Confidence != list[j].Confidence {
				return list[i].Confidence > list[j].Confidence
			}
			return list[i].Slug < list[j].Slug
		})
	}
	sortAssignments(autoPassing)
	sortAssignments(manualPassing)
	if maxTopics > 0 && len(autoPassing) > maxTopics {
		autoPassing = autoPassing[:maxTopics]
	}
	combined := make([]topicAssignment, 0, len(autoPassing)+len(manualPassing))
	combined = append(combined, autoPassing...)
	combined = append(combined, manualPassing...)
	sortAssignments(combined)
	return combined
}

// topicLoadArticle returns the article text and its embedding for the
// configured model. An empty vector means the article has no embedding yet.
func (m *TopicManager) topicLoadArticle(ctx context.Context, articleID int64) (title, contentText, extractedText string, vector []float32, err error) {
	var embedding db.Vector
	err = m.pool.QueryRow(ctx,
		`SELECT a.title, coalesce(a.content_text, ''), coalesce(a.extracted_text, ''), e.embedding
		 FROM articles a
		 LEFT JOIN article_embeddings e ON e.article_id = a.id AND e.model = $2
		 WHERE a.id = $1`,
		articleID, m.cfg.EmbedModel).Scan(&title, &contentText, &extractedText,
		&embedding)
	if errors.Is(err, db.ErrNoRows) {
		return "", "", "", nil, nil
	}
	if err != nil {
		return "", "", "", nil, fmt.Errorf("load article %d: %w", articleID, err)
	}
	return title, contentText, extractedText, embedding.Slice(), nil
}

// AssignArticleTopics scores one article against its candidate topics and
// replaces the article's topic assignments in one transaction.
func (m *TopicManager) AssignArticleTopics(ctx context.Context, articleID int64) error {
	title, contentText, extractedText, vector, err := m.topicLoadArticle(ctx, articleID)
	if err != nil {
		return err
	}
	if title == "" && len(vector) == 0 {
		return nil
	}

	candidates, err := m.topicLoadCandidates(ctx, vector)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	state := topicAssignmentState(title, topicBestExcerpt(contentText, extractedText, topicExcerptLimit), candidates)
	prompts := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		prompts[candidate.Slug] = candidate.question()
	}

	scores, err := m.decider.Decide(ctx, m.cfg.DeciderModel, state, prompts)
	if err != nil {
		return fmt.Errorf("decide topics for article %d: %w", articleID, err)
	}

	selected := topicSelectAssignments(candidates, scores, m.cfg.DecideThreshold, m.cfg.MaxTopicsPerArticle)
	return m.topicReplaceAssignments(ctx, articleID, selected)
}

type topicScoreArticle struct {
	id      int64
	title   string
	excerpt string
}

type topicScoreResult struct {
	articleID int64
	score     float64
	passed    bool
}

// scoreArticlesForCandidate runs the configured System One decider across
// articles in parallel using the exact custom/auto topic question format.
func (m *TopicManager) scoreArticlesForCandidate(
	ctx context.Context,
	candidate topicCandidate,
	articles []topicScoreArticle,
	workers int,
) ([]topicScoreResult, error) {
	if len(articles) == 0 {
		return nil, nil
	}
	if workers <= 0 {
		workers = topicBackfillWorkers
	}
	if len(articles) < workers {
		workers = len(articles)
	}

	workCh := make(chan topicScoreArticle, len(articles))
	for _, a := range articles {
		workCh <- a
	}
	close(workCh)

	results := make([]topicScoreResult, 0, len(articles))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	singleCandidate := []topicCandidate{candidate}
	question := candidate.question()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for article := range workCh {
				if workCtx.Err() != nil {
					return
				}
				state := topicAssignmentState(article.title, article.excerpt, singleCandidate)
				scores, decideErr := m.decider.Decide(workCtx, m.cfg.DeciderModel, state, map[string]string{
					candidate.Slug: question,
				})
				if decideErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("decide topic %q for article %d: %w", candidate.Slug, article.id, decideErr)
						cancel()
					}
					mu.Unlock()
					return
				}
				score := scores[candidate.Slug]
				mu.Lock()
				results = append(results, topicScoreResult{
					articleID: article.id,
					score:     score,
					passed:    score >= m.cfg.DecideThreshold,
				})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

// BackfillTopic evaluates one active topic (typically a newly created or edited
// custom prompt topic) against recent articles, attaching passing articles and
// removing stale non-matching assignments for that topic.
func (m *TopicManager) BackfillTopic(ctx context.Context, topicID int64, lookbackDays int) (int, error) {
	if lookbackDays <= 0 {
		lookbackDays = topicDefaultBackfillDays
	}

	var candidate topicCandidate
	err := m.pool.QueryRow(ctx, `
		SELECT id, slug, name, description, source, prompt
		FROM topics
		WHERE id = $1 AND status = 'active'`, topicID).
		Scan(&candidate.ID, &candidate.Slug, &candidate.Name, &candidate.Description, &candidate.Source, &candidate.Prompt)
	if errors.Is(err, db.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("load topic %d for backfill: %w", topicID, err)
	}

	rows, err := m.pool.Query(ctx, `
		SELECT id, title, coalesce(content_text, ''), coalesce(extracted_text, '')
		FROM articles
		WHERE published_at >= $1
		ORDER BY published_at DESC, id DESC
		LIMIT $2`, lookbackStart(lookbackDays), topicBackfillArticleLimit)
	if err != nil {
		return 0, fmt.Errorf("load recent articles for topic %d backfill: %w", topicID, err)
	}
	defer rows.Close()

	var articles []topicScoreArticle
	for rows.Next() {
		var (
			id            int64
			title         string
			contentText   string
			extractedText string
		)
		if err := rows.Scan(&id, &title, &contentText, &extractedText); err != nil {
			return 0, fmt.Errorf("scan backfill article: %w", err)
		}
		articles = append(articles, topicScoreArticle{
			id:      id,
			title:   title,
			excerpt: topicBestExcerpt(contentText, extractedText, topicExcerptLimit),
		})
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate backfill articles: %w", err)
	}
	if len(articles) == 0 {
		return 0, nil
	}

	results, err := m.scoreArticlesForCandidate(ctx, candidate, articles, topicBackfillWorkers)
	if err != nil {
		return 0, err
	}

	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin backfill commit for topic %d: %w", topicID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the topic row FOR SHARE so a concurrent DeleteTopic (FOR UPDATE)
	// cannot commit between this check and the article_topics inserts. On
	// SQLite the transaction already holds the database write lock.
	var lockedID int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM topics WHERE id = $1 AND status = 'active' `+tx.Dialect().ForShare(),
		topicID).Scan(&lockedID); err != nil {
		if errors.Is(err, db.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("lock topic %d for backfill commit: %w", topicID, err)
	}

	var matched int
	var dropIDs []int64
	for _, res := range results {
		if res.passed {
			matched++
			if _, err := tx.Exec(ctx, `
				INSERT INTO article_topics (article_id, topic_id, confidence, assigned_at)
				VALUES ($1, $2, $3, now())
				ON CONFLICT (article_id, topic_id) DO UPDATE SET
					confidence = EXCLUDED.confidence,
					assigned_at = now()`,
				res.articleID, topicID, float32(res.score)); err != nil {
				return 0, fmt.Errorf("upsert backfill topic %d article %d: %w", topicID, res.articleID, err)
			}
		} else {
			dropIDs = append(dropIDs, res.articleID)
		}
	}
	if len(dropIDs) > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM article_topics WHERE topic_id = $1 AND `+tx.Dialect().InArray("article_id", "$2"),
			topicID, dropIDs); err != nil {
			return 0, fmt.Errorf("prune non-matching articles for topic %d: %w", topicID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit backfill for topic %d: %w", topicID, err)
	}
	return matched, nil
}

// PreviewTopic evaluates a draft custom topic name and prompt against recent
// articles without persisting anything. When an Embedder is attached, it uses
// pgvector cosine similarity across the lookback window plus the newest posts
// so niche prompts find matching stories quickly before scoring with the exact
// same System One decider used by BackfillTopic.
func (m *TopicManager) PreviewTopic(ctx context.Context, name, prompt string, lookbackDays int) (*model.TopicPreview, error) {
	if lookbackDays <= 0 {
		lookbackDays = topicDefaultBackfillDays
	}

	since := lookbackStart(lookbackDays)
	var totalRecent int
	if err := m.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM articles
		WHERE published_at >= $1`,
		since).Scan(&totalRecent); err != nil {
		return nil, fmt.Errorf("count recent articles for topic preview: %w", err)
	}
	if totalRecent == 0 {
		return &model.TopicPreview{
			Matches:      []model.TopicPreviewArticle{},
			ScannedCount: 0,
			TotalRecent:  0,
			LookbackDays: lookbackDays,
		}, nil
	}

	type previewRow struct {
		id          int64
		title       string
		feedTitle   string
		url         string
		snippet     string
		excerpt     string
		publishedAt time.Time
	}

	seen := make(map[int64]bool, topicPreviewMaxCandidates)
	candidates := make([]previewRow, 0, topicPreviewMaxCandidates)
	appendRows := func(rows db.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var (
				row           previewRow
				contentText   string
				extractedText string
			)
			if err := rows.Scan(&row.id, &row.title, &row.feedTitle, &row.url, &contentText, &extractedText, &row.publishedAt); err != nil {
				return err
			}
			if seen[row.id] || len(candidates) >= topicPreviewMaxCandidates {
				continue
			}
			seen[row.id] = true
			excerpt := topicBestExcerpt(contentText, extractedText, topicExcerptLimit)
			row.excerpt = excerpt
			row.snippet = topicCompactSnippet(excerpt, topicPreviewSnippetLimit)
			candidates = append(candidates, row)
		}
		return rows.Err()
	}

	// Stage 1: Semantic recall over the lookback window when an Embedder is available.
	if m.embedder != nil && m.cfg.EmbedModel != "" {
		queryText := strings.TrimSpace(name) + ": " + strings.TrimSpace(prompt)
		vecs, embedErr := m.embedder.Embed(ctx, m.cfg.EmbedModel, []string{queryText})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if embedErr != nil {
			slog.Warn("topic preview embedding failed, falling back to recent articles", "error", embedErr)
		} else if len(vecs) > 0 && len(vecs[0]) > 0 {
			qVec := db.NewVector(vecs[0])
			rows, err := m.pool.Query(ctx, `
				SELECT a.id, a.title, coalesce(f.title, ''), a.url,
				       coalesce(a.content_text, ''), coalesce(a.extracted_text, ''), a.published_at
				FROM article_embeddings e
				JOIN articles a ON a.id = e.article_id
				JOIN feeds f ON f.id = a.feed_id
				WHERE e.model = $1
				  AND e.dims = $2
				  AND a.published_at >= $3
				ORDER BY `+m.pool.Dialect().CosineDistance("e.embedding", "$4")+`
				LIMIT $5`,
				m.cfg.EmbedModel, len(vecs[0]), since, qVec, topicPreviewSemanticLimit)
			if err != nil {
				return nil, fmt.Errorf("load semantic preview candidates: %w", err)
			}
			if err := appendRows(rows); err != nil {
				return nil, fmt.Errorf("scan semantic preview candidates: %w", err)
			}
		}
	}

	// Stage 2: Supplement with most recent posts (covers unembedded posts or fallback).
	recentLimit := topicPreviewRecentLimit
	if len(candidates) == 0 {
		recentLimit = topicPreviewMaxCandidates
	}
	if len(candidates) < topicPreviewMaxCandidates {
		rows, err := m.pool.Query(ctx, `
			SELECT a.id, a.title, coalesce(f.title, ''), a.url,
			       coalesce(a.content_text, ''), coalesce(a.extracted_text, ''), a.published_at
			FROM articles a
			JOIN feeds f ON f.id = a.feed_id
			WHERE a.published_at >= $1
			ORDER BY a.published_at DESC, a.id DESC
			LIMIT $2`, since, recentLimit)
		if err != nil {
			return nil, fmt.Errorf("load recent preview candidates: %w", err)
		}
		if err := appendRows(rows); err != nil {
			return nil, fmt.Errorf("scan recent preview candidates: %w", err)
		}
	}

	scoreInputs := make([]topicScoreArticle, len(candidates))
	byID := make(map[int64]previewRow, len(candidates))
	for i, c := range candidates {
		scoreInputs[i] = topicScoreArticle{
			id:      c.id,
			title:   c.title,
			excerpt: c.excerpt,
		}
		byID[c.id] = c
	}

	draftCandidate := topicCandidate{
		Slug:   "preview",
		Name:   strings.TrimSpace(name),
		Source: "manual",
		Prompt: strings.TrimSpace(prompt),
	}
	scored, err := m.scoreArticlesForCandidate(ctx, draftCandidate, scoreInputs, topicPreviewWorkers)
	if err != nil {
		return nil, err
	}

	matches := make([]model.TopicPreviewArticle, 0)
	for _, res := range scored {
		if !res.passed {
			continue
		}
		row := byID[res.articleID]
		matches = append(matches, model.TopicPreviewArticle{
			ID:          row.id,
			Title:       row.title,
			FeedTitle:   row.feedTitle,
			URL:         row.url,
			Snippet:     row.snippet,
			PublishedAt: row.publishedAt,
			Confidence:  res.score,
		})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Confidence != matches[j].Confidence {
			return matches[i].Confidence > matches[j].Confidence
		}
		if !matches[i].PublishedAt.Equal(matches[j].PublishedAt) {
			return matches[i].PublishedAt.After(matches[j].PublishedAt)
		}
		return matches[i].ID > matches[j].ID
	})
	if len(matches) > topicPreviewMaxMatches {
		matches = matches[:topicPreviewMaxMatches]
	}

	return &model.TopicPreview{
		Matches:      matches,
		ScannedCount: len(candidates),
		TotalRecent:  totalRecent,
		LookbackDays: lookbackDays,
	}, nil
}

// lookbackStart returns the earliest published_at inside a lookback of
// days, matching Postgres's now() - days * interval '1 day' in a UTC session.
func lookbackStart(days int) time.Time {
	return time.Now().UTC().AddDate(0, 0, -days)
}

func topicCompactSnippet(text string, limit int) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if limit <= 0 || utf8.RuneCountInString(collapsed) <= limit {
		return collapsed
	}
	return strings.TrimSpace(string([]rune(collapsed)[:limit-1])) + "…"
}

// topicBestExcerpt prefers substantive feed text and supplements it with the
// extracted text when the feed text is short, then trims to limit runes.
func topicBestExcerpt(contentText, extractedText string, limit int) string {
	contentText = strings.TrimSpace(contentText)
	extractedText = strings.TrimSpace(extractedText)
	text := contentText
	if utf8.RuneCountInString(contentText) < 400 && utf8.RuneCountInString(extractedText) > utf8.RuneCountInString(contentText) {
		text = extractedText
	}
	return topicTruncateRunes(text, limit)
}

func topicTruncateRunes(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

func topicAssignmentState(title, excerpt string, candidates []topicCandidate) string {
	var builder strings.Builder
	builder.WriteString("Article title: ")
	builder.WriteString(title)
	builder.WriteString("\n\nArticle excerpt:\n")
	builder.WriteString(excerpt)
	builder.WriteString("\n\nCandidate topics:\n")
	for _, candidate := range candidates {
		if candidate.Source == "manual" {
			fmt.Fprintf(&builder, "- %s (custom topic): %s\n", candidate.Name, candidate.criteria())
		} else {
			fmt.Fprintf(&builder, "- %s: %s\n", candidate.Name, candidate.Description)
		}
	}
	return builder.String()
}

// topicReplaceAssignments makes the selected set the article's complete set
// of topic assignments. An empty selection deletes every existing assignment.
func (m *TopicManager) topicReplaceAssignments(ctx context.Context, articleID int64, selected []topicAssignment) error {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin article topic transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if len(selected) == 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM article_topics WHERE article_id = $1`, articleID); err != nil {
			return fmt.Errorf("clear topic assignments for article %d: %w", articleID, err)
		}
	} else {
		topicIDs := make([]int64, len(selected))
		for i := range selected {
			topicIDs[i] = selected[i].TopicID
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM article_topics
			 WHERE article_id = $1 AND `+tx.Dialect().NotInArray("topic_id", "$2"),
			articleID, topicIDs); err != nil {
			return fmt.Errorf("replace topic assignments for article %d: %w", articleID, err)
		}
		for _, assignment := range selected {
			if _, err := tx.Exec(ctx,
				`INSERT INTO article_topics (article_id, topic_id, confidence, assigned_at)
				 VALUES ($1, $2, $3, now())
				 ON CONFLICT (article_id, topic_id) DO UPDATE SET
				     confidence = EXCLUDED.confidence,
				     assigned_at = now()`,
				articleID, assignment.TopicID, float32(assignment.Confidence)); err != nil {
				return fmt.Errorf("upsert topic assignment for article %d topic %q: %w", articleID, assignment.Slug, err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit topic assignments for article %d: %w", articleID, err)
	}
	return nil
}
