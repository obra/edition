package clustering

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/feeds"
	"github.com/obra/edition/internal/model"
	"github.com/pgvector/pgvector-go"
)

const (
	storyDefaultSimThreshold    = 0.72
	storyDefaultDecideThreshold = 0.70
	storyDefaultWindowHours     = 72
	storyVectorLimit            = 5
	storyMaxCandidates          = 10
	storyCandidateExcerptRunes  = 400
)

// StoryConfig pins the models and decision thresholds used for story
// clustering. Zero values fall back to the defaults tuned in the design.
type StoryConfig struct {
	EmbedModel      string
	DeciderModel    string
	SimThreshold    float32
	DecideThreshold float64
	WindowHours     int
}

// StoryClusterer attaches newly embedded articles to tight story clusters.
type StoryClusterer struct {
	pool     db.DB
	decider  model.Decider
	enqueuer model.JobEnqueuer
	cfg      StoryConfig
}

// NewStoryClusterer returns a clusterer with defaults applied to zero config
// values.
func NewStoryClusterer(pool db.DB, decider model.Decider, enqueuer model.JobEnqueuer, cfg StoryConfig) *StoryClusterer {
	if cfg.SimThreshold == 0 {
		cfg.SimThreshold = storyDefaultSimThreshold
	}
	if cfg.DecideThreshold == 0 {
		cfg.DecideThreshold = storyDefaultDecideThreshold
	}
	if cfg.WindowHours == 0 {
		cfg.WindowHours = storyDefaultWindowHours
	}
	return &StoryClusterer{
		pool:     pool,
		decider:  decider,
		enqueuer: enqueuer,
		cfg:      cfg,
	}
}

type storyEmbeddedArticle struct {
	id             int64
	feedID         int64
	title          string
	url            string
	canonicalURL   string
	linkedURLs     []string
	contentText    string
	extractedText  string
	publishedAt    time.Time
	embeddingModel string
	dims           int
	vector         []float32
}

type storyCandidate struct {
	kind        string
	id          int64
	title       string
	excerpt     string
	url         string
	feedURL     string
	feedID      int64
	publishedAt time.Time
	vector      []float32
}

// ClusterArticle attaches articleID to an existing or new story cluster when a
// candidate passes the decision threshold. It returns 0 when the article stays
// standalone.
func (c *StoryClusterer) ClusterArticle(ctx context.Context, articleID int64) (int64, error) {
	var existingClusterID int64
	err := c.pool.QueryRow(ctx,
		`SELECT cluster_id FROM story_cluster_articles WHERE article_id = $1`,
		articleID).Scan(&existingClusterID)
	if err == nil {
		return existingClusterID, nil
	}
	if !errors.Is(err, db.ErrNoRows) {
		return 0, fmt.Errorf("look up cluster for article %d: %w", articleID, err)
	}

	article, err := c.loadArticle(ctx, articleID)
	if err != nil {
		return 0, err
	}
	window := time.Duration(c.cfg.WindowHours) * time.Hour
	windowStart := article.publishedAt.Add(-window)
	windowEnd := article.publishedAt.Add(window)

	linkCandidates, err := c.linkCandidates(ctx, article, windowStart, windowEnd)
	if err != nil {
		return 0, err
	}
	clusterCandidates, err := c.vectorClusterCandidates(ctx, article, windowStart, windowEnd)
	if err != nil {
		return 0, err
	}
	articleCandidates, err := c.vectorArticleCandidates(ctx, article, windowStart, windowEnd)
	if err != nil {
		return 0, err
	}

	candidates := storyCombineCandidates(linkCandidates, clusterCandidates, articleCandidates)
	if len(candidates) == 0 {
		return 0, nil
	}

	state, prompts := storyDecisionState(article, candidates)
	scores, err := c.decider.Decide(ctx, c.cfg.DeciderModel, state, prompts)
	if err != nil {
		return 0, fmt.Errorf("decide story candidates for article %d: %w", articleID, err)
	}

	bestIndex := -1
	bestScore := 0.0
	for i := range candidates {
		score := scores[fmt.Sprintf("cand_%d", i+1)]
		if score >= c.cfg.DecideThreshold && score > bestScore {
			bestIndex = i
			bestScore = score
		}
	}
	if bestIndex == -1 {
		return 0, nil
	}

	var (
		clusterID            int64
		articleCount         int
		overviewArticleCount int
	)
	best := candidates[bestIndex]
	switch best.kind {
	case "cluster":
		clusterID, articleCount, overviewArticleCount, err = c.attachToCluster(ctx, best, article, bestScore)
	case "article":
		clusterID, articleCount, overviewArticleCount, err = c.createCluster(ctx, best, article, bestScore)
	default:
		return 0, fmt.Errorf("unknown candidate kind %q", best.kind)
	}
	if err != nil {
		return 0, err
	}

	if ShouldRefreshOverview(articleCount, overviewArticleCount) {
		payload := map[string]any{"cluster_id": clusterID}
		dedupeKey := fmt.Sprintf("cluster_overview:%d:%d", clusterID, articleCount)
		if err := c.enqueuer.Enqueue(ctx, "cluster_overview", dedupeKey, payload); err != nil {
			return 0, fmt.Errorf("enqueue cluster overview for cluster %d: %w", clusterID, err)
		}
	}
	return clusterID, nil
}

func (c *StoryClusterer) loadArticle(ctx context.Context, articleID int64) (storyEmbeddedArticle, error) {
	article := storyEmbeddedArticle{id: articleID}
	err := c.pool.QueryRow(ctx, `
		SELECT feed_id, title, url, COALESCE(canonical_url, ''), linked_urls,
			COALESCE(content_text, ''), COALESCE(extracted_text, ''), published_at
		FROM articles
		WHERE id = $1`, articleID).Scan(
		&article.feedID,
		&article.title,
		&article.url,
		&article.canonicalURL,
		&article.linkedURLs,
		&article.contentText,
		&article.extractedText,
		&article.publishedAt,
	)
	if errors.Is(err, db.ErrNoRows) {
		return article, fmt.Errorf("article %d not found", articleID)
	}
	if err != nil {
		return article, fmt.Errorf("load article %d: %w", articleID, err)
	}

	var (
		dims int
		vec  db.Vector
	)
	if c.cfg.EmbedModel != "" {
		article.embeddingModel = c.cfg.EmbedModel
		err = c.pool.QueryRow(ctx, `
			SELECT dims, embedding
			FROM article_embeddings
			WHERE article_id = $1 AND model = $2`,
			articleID, article.embeddingModel).Scan(&dims, &vec)
	} else {
		err = c.pool.QueryRow(ctx, `
			SELECT model, dims, embedding
			FROM article_embeddings
			WHERE article_id = $1
			ORDER BY created_at DESC
			LIMIT 1`, articleID).Scan(&article.embeddingModel, &dims, &vec)
	}
	if errors.Is(err, db.ErrNoRows) {
		return article, fmt.Errorf("article %d has no embedding for model %q", articleID, article.embeddingModel)
	}
	if err != nil {
		return article, fmt.Errorf("load embedding for article %d: %w", articleID, err)
	}
	article.dims = dims
	article.vector = vec.Slice()
	return article, nil
}

func (c *StoryClusterer) linkCandidates(ctx context.Context, article storyEmbeddedArticle, windowStart, windowEnd time.Time) ([]storyCandidate, error) {
	canonical := storySpecificURL(article.canonicalURL)
	linked := storySpecificURLs(article.linkedURLs)
	if canonical == "" && len(linked) == 0 {
		return nil, nil
	}
	// An empty $5 matches nothing, so the linked-URL branch needs no
	// cardinality guard. $8 is the canonical URL as a one-element array for
	// the linked_urls containment test.
	d := c.pool.Dialect()
	rows, err := c.pool.Query(ctx, `
		SELECT a.id, a.title, a.published_at, a.url, a.feed_id,
			COALESCE(a.content_text, ''), COALESCE(a.extracted_text, ''),
			COALESCE(f.url, ''),
			COALESCE(sc.headline, ''), COALESCE(sca.cluster_id, 0),
			e.embedding
		FROM articles a
		JOIN feeds f ON f.id = a.feed_id
		LEFT JOIN story_cluster_articles sca ON sca.article_id = a.id
		LEFT JOIN story_clusters sc ON sc.id = sca.cluster_id
		LEFT JOIN article_embeddings e
			ON e.article_id = a.id AND e.model = $6 AND e.dims = $7
		WHERE a.id <> $1
			AND a.published_at >= $2 AND a.published_at <= $3
			AND (
				($4 <> '' AND (a.canonical_url = $4 OR `+d.ArrayOverlaps("a.linked_urls", "$8")+`))
				OR `+d.InArray("a.canonical_url", "$5")+`
				OR `+d.ArrayOverlaps("a.linked_urls", "$5")+`
			)
		ORDER BY a.published_at DESC, a.id ASC
		LIMIT 6`,
		article.id, windowStart, windowEnd, canonical, linked,
		article.embeddingModel, article.dims, []string{canonical})
	if err != nil {
		return nil, fmt.Errorf("load link candidates for article %d: %w", article.id, err)
	}
	defer rows.Close()

	var candidates []storyCandidate
	for rows.Next() {
		var (
			articleID     int64
			title         string
			publishedAt   time.Time
			articleURL    string
			feedID        int64
			contentText   string
			extractedText string
			feedURL       string
			headline      string
			clusterID     int64
			embedding     db.Vector
		)
		if err := rows.Scan(
			&articleID, &title, &publishedAt, &articleURL, &feedID,
			&contentText, &extractedText, &feedURL, &headline, &clusterID,
			&embedding,
		); err != nil {
			return nil, fmt.Errorf("scan link candidate for article %d: %w", article.id, err)
		}

		candidate := storyCandidate{
			excerpt:     storyExcerpt(contentText, extractedText, storyCandidateExcerptRunes),
			feedURL:     feedURL,
			feedID:      feedID,
			publishedAt: publishedAt,
			vector:      embedding.Slice(),
		}
		if clusterID != 0 {
			candidate.kind = "cluster"
			candidate.id = clusterID
			candidate.title = headline
		} else {
			candidate.kind = "article"
			candidate.id = articleID
			candidate.title = title
			candidate.url = articleURL
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read link candidates for article %d: %w", article.id, err)
	}
	return candidates, nil
}

func (c *StoryClusterer) vectorClusterCandidates(ctx context.Context, article storyEmbeddedArticle, windowStart, windowEnd time.Time) ([]storyCandidate, error) {
	d := c.pool.Dialect()
	distance, param := storyVectorDistance(d, "sc.centroid", article.dims, article.vector, "$1")
	// latestMember joins each cluster's newest article as a. SQLite has no
	// LATERAL, so it joins on a correlated subquery for that article's id.
	latestMember := `
		LEFT JOIN LATERAL (
			SELECT m.id, m.title, m.url, m.feed_id, m.published_at,
				m.content_text, m.extracted_text
			FROM story_cluster_articles sca
			JOIN articles m ON m.id = sca.article_id
			WHERE sca.cluster_id = sc.id
			ORDER BY m.published_at DESC, m.id DESC
			LIMIT 1
		) a ON true`
	if d == db.SQLite {
		latestMember = `
		LEFT JOIN articles a ON a.id = (
			SELECT m.id
			FROM story_cluster_articles sca
			JOIN articles m ON m.id = sca.article_id
			WHERE sca.cluster_id = sc.id
			ORDER BY m.published_at DESC, m.id DESC
			LIMIT 1
		)`
	}
	query := fmt.Sprintf(`
		SELECT sc.id, sc.headline,
			COALESCE(a.title, ''), COALESCE(a.url, ''),
			COALESCE(a.feed_id, 0), COALESCE(a.published_at, sc.last_published_at),
			COALESCE(a.content_text, ''), COALESCE(a.extracted_text, ''),
			COALESCE(f.url, '')
		FROM story_clusters sc%s
		LEFT JOIN feeds f ON f.id = a.feed_id
		WHERE sc.embedding_model = $2
			AND sc.centroid_dims = $3
			AND sc.centroid IS NOT NULL
			AND sc.last_published_at >= $4 AND sc.last_published_at <= $5
			AND 1 - %s >= $6
		ORDER BY %s
		LIMIT %d`, latestMember, distance, distance, storyVectorLimit)

	rows, err := c.pool.Query(ctx, query, param, article.embeddingModel, article.dims,
		windowStart, windowEnd, float64(c.cfg.SimThreshold))
	if err != nil {
		return nil, fmt.Errorf("load vector cluster candidates for article %d: %w", article.id, err)
	}
	defer rows.Close()

	var candidates []storyCandidate
	for rows.Next() {
		var (
			clusterID     int64
			headline      string
			title         string
			articleURL    string
			feedID        int64
			publishedAt   time.Time
			contentText   string
			extractedText string
			feedURL       string
		)
		if err := rows.Scan(
			&clusterID, &headline,
			&title, &articleURL,
			&feedID, &publishedAt,
			&contentText, &extractedText,
			&feedURL,
		); err != nil {
			return nil, fmt.Errorf("scan vector cluster candidate for article %d: %w", article.id, err)
		}
		candidates = append(candidates, storyCandidate{
			kind:        "cluster",
			id:          clusterID,
			title:       headline,
			excerpt:     storyExcerpt(contentText, extractedText, storyCandidateExcerptRunes),
			url:         articleURL,
			feedURL:     feedURL,
			feedID:      feedID,
			publishedAt: publishedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read vector cluster candidates for article %d: %w", article.id, err)
	}
	return candidates, nil
}

func (c *StoryClusterer) vectorArticleCandidates(ctx context.Context, article storyEmbeddedArticle, windowStart, windowEnd time.Time) ([]storyCandidate, error) {
	distance, param := storyVectorDistance(c.pool.Dialect(), "e.embedding", article.dims, article.vector, "$1")
	query := fmt.Sprintf(`
		SELECT a.id, a.title, a.url, a.feed_id, a.published_at,
			COALESCE(a.content_text, ''), COALESCE(a.extracted_text, ''),
			COALESCE(f.url, ''),
			e.embedding
		FROM article_embeddings e
		JOIN articles a ON a.id = e.article_id
		JOIN feeds f ON f.id = a.feed_id
		WHERE e.model = $2 AND e.dims = $3
			AND a.id <> $4
			AND a.published_at >= $5 AND a.published_at <= $6
			AND NOT EXISTS (
				SELECT 1 FROM story_cluster_articles sca WHERE sca.article_id = a.id
			)
			AND 1 - %s >= $7
		ORDER BY %s
		LIMIT %d`, distance, distance, storyVectorLimit)

	rows, err := c.pool.Query(ctx, query, param, article.embeddingModel, article.dims,
		article.id, windowStart, windowEnd, float64(c.cfg.SimThreshold))
	if err != nil {
		return nil, fmt.Errorf("load vector article candidates for article %d: %w", article.id, err)
	}
	defer rows.Close()

	var candidates []storyCandidate
	for rows.Next() {
		var (
			articleID     int64
			title         string
			articleURL    string
			feedID        int64
			publishedAt   time.Time
			contentText   string
			extractedText string
			feedURL       string
			embedding     db.Vector
		)
		if err := rows.Scan(
			&articleID, &title, &articleURL, &feedID, &publishedAt,
			&contentText, &extractedText, &feedURL, &embedding,
		); err != nil {
			return nil, fmt.Errorf("scan vector article candidate for article %d: %w", article.id, err)
		}
		candidates = append(candidates, storyCandidate{
			kind:        "article",
			id:          articleID,
			title:       title,
			excerpt:     storyExcerpt(contentText, extractedText, storyCandidateExcerptRunes),
			url:         articleURL,
			feedURL:     feedURL,
			feedID:      feedID,
			publishedAt: publishedAt,
			vector:      embedding.Slice(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read vector article candidates for article %d: %w", article.id, err)
	}
	return candidates, nil
}

func storySpecificURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !feeds.IsSpecificStoryURL(trimmed) {
		return ""
	}
	return trimmed
}

func storySpecificURLs(urls []string) []string {
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		if cleaned := storySpecificURL(raw); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

func storyCombineCandidates(groups ...[]storyCandidate) []storyCandidate {
	// Reserve balanced slots across groups (link matches, vector clusters,
	// vector articles) so noisy link overlap cannot starve vector cluster
	// matches, then backfill any remaining slots up to storyMaxCandidates.
	reserved := []int{4, 4, 2}
	seen := make(map[string]struct{})
	var combined []storyCandidate
	appendCandidate := func(candidate storyCandidate) bool {
		if len(combined) >= storyMaxCandidates {
			return false
		}
		key := candidate.kind + ":" + strconv.FormatInt(candidate.id, 10)
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
		combined = append(combined, candidate)
		return len(combined) < storyMaxCandidates
	}

	for i, group := range groups {
		quota := storyMaxCandidates
		if i < len(reserved) {
			quota = reserved[i]
		}
		added := 0
		for _, candidate := range group {
			if added >= quota {
				break
			}
			before := len(combined)
			if !appendCandidate(candidate) {
				return combined
			}
			if len(combined) > before {
				added++
			}
		}
	}

	for _, group := range groups {
		for _, candidate := range group {
			if !appendCandidate(candidate) {
				return combined
			}
		}
	}
	return combined
}

func storyDecisionState(article storyEmbeddedArticle, candidates []storyCandidate) (string, map[string]string) {
	var state strings.Builder
	state.WriteString("New article\n")
	fmt.Fprintf(&state, "Title: %s\n", article.title)
	fmt.Fprintf(&state, "Excerpt: %s\n", storyExcerpt(article.contentText, article.extractedText, storyCandidateExcerptRunes))
	if domain := storyLinkedDomain(article.linkedURLs); domain != "" {
		fmt.Fprintf(&state, "Linked URL domain: %s\n", domain)
	}
	state.WriteString("\nCandidates\n")

	prompts := make(map[string]string, len(candidates))
	for i, candidate := range candidates {
		number := i + 1
		fmt.Fprintf(&state, "Candidate %d (%s)\n", number, candidate.kind)
		fmt.Fprintf(&state, "Title: %s\n", candidate.title)
		fmt.Fprintf(&state, "Excerpt: %s\n", candidate.excerpt)
		if candidate.url != "" {
			fmt.Fprintf(&state, "URL: %s\n", candidate.url)
		}
		if candidate.feedURL != "" {
			fmt.Fprintf(&state, "Feed: %s\n", candidate.feedURL)
		}
		state.WriteString("\n")
		prompts[fmt.Sprintf("cand_%d", number)] = storyCandidateQuestion(number)
	}
	return state.String(), prompts
}

func storyCandidateQuestion(number int) string {
	return fmt.Sprintf(
		"Does the new article cover the exact same specific news event, announcement, product launch, paper, or recurring deal roundup as Candidate %d? "+
			"Answer yes only if a reader who read Candidate %d would treat the new article as another take on the same item, not merely the same broad industry.",
		number, number)
}

func storyLinkedDomain(linkedURLs []string) string {
	for _, raw := range linkedURLs {
		parsed, err := url.Parse(raw)
		if err == nil && parsed.Hostname() != "" {
			return parsed.Hostname()
		}
	}
	return ""
}

func storyExcerpt(contentText, extractedText string, limit int) string {
	return storyTruncateRunes(storyBestBody(contentText, extractedText), limit)
}

func (c *StoryClusterer) attachToCluster(ctx context.Context, candidate storyCandidate, article storyEmbeddedArticle, score float64) (int64, int, int, error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin cluster attach: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		articleCount         int
		overviewArticleCount int
		centroid             db.Vector
	)
	err = tx.QueryRow(ctx, `
		SELECT article_count, overview_article_count, centroid
		FROM story_clusters
		WHERE id = $1
		`+tx.Dialect().ForUpdate(), candidate.id).Scan(&articleCount, &overviewArticleCount,
		&centroid)
	if errors.Is(err, db.ErrNoRows) {
		return 0, 0, 0, fmt.Errorf("cluster %d no longer exists", candidate.id)
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("lock cluster %d: %w", candidate.id, err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO story_cluster_articles (cluster_id, article_id, match_score)
		VALUES ($1, $2, $3)`,
		candidate.id, article.id, score); err != nil {
		return 0, 0, 0, fmt.Errorf("attach article %d to cluster %d: %w", article.id, candidate.id, err)
	}

	newCentroid := storyMergedCentroid(centroid.Slice(), articleCount, article.vector)
	var (
		updatedCount    int
		updatedOverview int
	)
	err = tx.QueryRow(ctx, `
		UPDATE story_clusters AS sc
		SET article_count = sc.article_count + 1,
			distinct_feed_count = (
				SELECT count(DISTINCT a.feed_id)
				FROM story_cluster_articles sca
				JOIN articles a ON a.id = sca.article_id
				WHERE sca.cluster_id = sc.id
			),
			first_published_at = (
				SELECT min(a.published_at)
				FROM story_cluster_articles sca
				JOIN articles a ON a.id = sca.article_id
				WHERE sca.cluster_id = sc.id
			),
			last_published_at = (
				SELECT max(a.published_at)
				FROM story_cluster_articles sca
				JOIN articles a ON a.id = sca.article_id
				WHERE sca.cluster_id = sc.id
			),
			centroid = $2,
			updated_at = now()
		WHERE sc.id = $1
		RETURNING article_count, overview_article_count`,
		candidate.id, storyVectorParam(newCentroid)).Scan(&updatedCount, &updatedOverview)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("update cluster %d: %w", candidate.id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, 0, fmt.Errorf("commit cluster attach: %w", err)
	}
	return candidate.id, updatedCount, updatedOverview, nil
}

func (c *StoryClusterer) createCluster(ctx context.Context, candidate storyCandidate, article storyEmbeddedArticle, score float64) (int64, int, int, error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin cluster creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	headline := article.title
	firstPublished := article.publishedAt
	lastPublished := article.publishedAt
	switch {
	case candidate.publishedAt.Before(article.publishedAt):
		headline = candidate.title
		firstPublished = candidate.publishedAt
		lastPublished = article.publishedAt
	case article.publishedAt.Before(candidate.publishedAt):
		firstPublished = article.publishedAt
		lastPublished = candidate.publishedAt
	}

	distinctFeeds := 1
	if candidate.feedID != article.feedID {
		distinctFeeds = 2
	}
	centroid := storyPairCentroid(candidate.vector, article.vector)

	var clusterID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO story_clusters (
			headline, embedding_model, centroid_dims, centroid,
			first_published_at, last_published_at, article_count,
			distinct_feed_count, overview_article_count
		) VALUES ($1, $2, $3, $4, $5, $6, 2, $7, 0)
		RETURNING id`,
		headline, article.embeddingModel, article.dims, storyVectorParam(centroid),
		firstPublished, lastPublished, distinctFeeds).Scan(&clusterID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("create cluster for article %d: %w", article.id, err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO story_cluster_articles (cluster_id, article_id, match_score)
		VALUES ($1, $2, 1.0), ($1, $3, $4)`,
		clusterID, candidate.id, article.id, score); err != nil {
		return 0, 0, 0, fmt.Errorf("attach pair to cluster %d: %w", clusterID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, 0, fmt.Errorf("commit cluster creation: %w", err)
	}
	return clusterID, 2, 0, nil
}

// storyVectorDistance returns the cosine distance between column and the
// vector parameter param, and the argument to bind to param. On Postgres the
// column is cast to match the per-dimension HNSW expression indexes, so
// ORDER BY distance can use them. SQLite has no ANN index and scans.
func storyVectorDistance(d db.Dialect, column string, dims int, vec []float32, param string) (string, any) {
	if d == db.SQLite {
		return d.CosineDistance(column, param), db.NewVector(vec)
	}
	switch dims {
	case 768:
		return d.CosineDistance(column+"::vector(768)", param), db.NewVector(vec)
	case 1024:
		return d.CosineDistance(column+"::vector(1024)", param), db.NewVector(vec)
	case 3584:
		return d.CosineDistance(column+"::halfvec(3584)", param), pgvector.NewHalfVector(vec)
	default:
		return d.CosineDistance(column, param), db.NewVector(vec)
	}
}

func storyVectorParam(vec []float32) any {
	if len(vec) == 0 {
		return nil
	}
	return db.NewVector(vec)
}

func storyPairCentroid(first, second []float32) []float32 {
	if len(first) == 0 || len(second) == 0 || len(first) != len(second) {
		return nil
	}
	mean := make([]float32, len(first))
	for i := range first {
		mean[i] = float32((float64(first[i]) + float64(second[i])) / 2)
	}
	return storyNormalize(mean)
}

func storyMergedCentroid(old []float32, oldCount int, newVector []float32) []float32 {
	if len(newVector) == 0 {
		return nil
	}
	if len(old) == 0 || oldCount == 0 {
		return storyNormalize(newVector)
	}
	if len(old) != len(newVector) {
		return nil
	}
	merged := make([]float32, len(old))
	for i := range old {
		merged[i] = float32((float64(old[i])*float64(oldCount) + float64(newVector[i])) / float64(oldCount+1))
	}
	return storyNormalize(merged)
}

func storyNormalize(vec []float32) []float32 {
	if len(vec) == 0 {
		return nil
	}
	var sumSquares float64
	for _, value := range vec {
		sumSquares += float64(value) * float64(value)
	}
	if sumSquares == 0 {
		return nil
	}
	norm := math.Sqrt(sumSquares)
	normalized := make([]float32, len(vec))
	for i, value := range vec {
		normalized[i] = float32(float64(value) / norm)
	}
	return normalized
}

// ShouldRefreshOverview reports whether a cluster's neutral overview should be
// regenerated for its current size. It throttles regeneration at 2, 4, 7, and
// 12 articles and then every five additional articles.
func ShouldRefreshOverview(articleCount, overviewArticleCount int) bool {
	if articleCount < 2 {
		return false
	}
	if overviewArticleCount == 0 {
		return true
	}
	for _, threshold := range []int{4, 7, 12} {
		if articleCount >= threshold && overviewArticleCount < threshold {
			return true
		}
	}
	if articleCount >= 12 && articleCount-overviewArticleCount >= 5 {
		return true
	}
	return false
}
