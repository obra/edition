// Package ranking computes per-article affinity and rank scores for the
// attention firewall.
package ranking

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/obra/edition/internal/db"
)

const (
	rankRecentWindowDays      = 30
	rankSimilarityFloor       = 0.55
	rankTopFeedbackSources    = 3
	rankFeedbackHalfLifeDays  = 90.0
	rankTopicWeight           = 0.55
	rankEmbedWeight           = 0.45
	rankAgeHalfLifeHours      = 36.0
	rankFeedCorroborationCoef = 0.35
	// rankUpsertChunkRows bounds rows per multi-row INSERT, keeping the
	// three parameters per row well under both backends' parameter limits.
	rankUpsertChunkRows = 500
)

// Ranker recomputes article affinity and dim state from explicit feedback,
// topic votes, and embedding similarity to previously rated articles and
// story clusters.
type Ranker struct {
	pool         db.DB
	embedModel   string
	dimThreshold float64
}

// NewRanker builds a Ranker. embedModel selects which article and cluster
// vectors participate in the embedding component; dimThreshold is the
// affinity at or below which an article is soft-dimmed.
func NewRanker(pool db.DB, embedModel string, dimThreshold float64) *Ranker {
	return &Ranker{pool: pool, embedModel: embedModel, dimThreshold: dimThreshold}
}

// ComputeRankScore implements the attention-firewall sort score. Future
// published dates produce a negative age, which clamps to zero so recency
// credit never exceeds 1.0.
func (r *Ranker) ComputeRankScore(affinity float64, ageHours float64, distinctFeedCount int) float64 {
	return 2.0*affinity +
		math.Exp(-math.Max(ageHours, 0)/rankAgeHalfLifeHours) +
		rankFeedCorroborationCoef*math.Log(math.Max(float64(distinctFeedCount), 1))
}

// rankArticleState is one unread article in the recompute window. FeedID,
// PublishedAt, and DistinctFeedCount travel with the article so callers can
// reuse the same context when they turn affinity into a rank score.
type rankArticleState struct {
	id                int64
	feedID            int64
	publishedAt       time.Time
	clusterID         int64
	distinctFeedCount int
}

type rankFeedbackSource struct {
	value     int16
	createdAt time.Time
	vector    []float32
}

type rankCandidate struct {
	sim          float64
	contribution float64
}

type rankScoreRow struct {
	articleID int64
	affinity  float64
	dimmed    bool
}

// RecomputeRecent upserts article_scores for unread articles published in the
// last 30 days (including future-dated articles). It never writes to the
// articles table, so dimming cannot mark anything read.
func (r *Ranker) RecomputeRecent(ctx context.Context) error {
	targets, err := r.loadTargets(ctx)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}

	ids := make([]int64, len(targets))
	for i, target := range targets {
		ids[i] = target.id
	}

	clusterByArticle, feedsByCluster, err := r.loadClusterContext(ctx, ids)
	if err != nil {
		return err
	}
	for i := range targets {
		if clusterID, ok := clusterByArticle[targets[i].id]; ok {
			targets[i].clusterID = clusterID
			targets[i].distinctFeedCount = feedsByCluster[clusterID]
		} else {
			targets[i].distinctFeedCount = 1
		}
	}

	clusterIDs := make([]int64, 0, len(feedsByCluster))
	for clusterID := range feedsByCluster {
		clusterIDs = append(clusterIDs, clusterID)
	}
	articleVotes, clusterVotes, err := r.loadExplicitFeedback(ctx, ids, clusterIDs)
	if err != nil {
		return err
	}
	topicScores, err := r.loadTopicScores(ctx, ids)
	if err != nil {
		return err
	}
	embeddings, err := r.loadArticleEmbeddings(ctx, ids)
	if err != nil {
		return err
	}
	sources, err := r.loadFeedbackSources(ctx)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	rows := make([]rankScoreRow, 0, len(targets))
	for _, target := range targets {
		explicit, hasExplicit := int16(0), false
		if value, ok := articleVotes[target.id]; ok {
			explicit, hasExplicit = value, true
		} else if target.clusterID != 0 {
			if value, ok := clusterVotes[target.clusterID]; ok {
				explicit, hasExplicit = value, true
			}
		}

		var affinity float64
		var dimmed bool
		if hasExplicit {
			affinity = float64(explicit)
			dimmed = explicit == -1 || affinity <= r.dimThreshold
		} else {
			topicScore := topicScores[target.id]
			embedScore := rankEmbedScore(embeddings[target.id], sources, now)
			affinity = rankClamp(rankTopicWeight*topicScore + rankEmbedWeight*embedScore)
			dimmed = affinity <= r.dimThreshold
		}
		rows = append(rows, rankScoreRow{articleID: target.id, affinity: affinity, dimmed: dimmed})
	}

	return r.upsertScores(ctx, rows)
}

func (r *Ranker) loadTargets(ctx context.Context) ([]rankArticleState, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, feed_id, published_at
		FROM articles
		WHERE NOT is_read
		  AND published_at >= `+rankRecentCutoff(r.pool.Dialect()))
	if err != nil {
		return nil, fmt.Errorf("rank: load targets: %w", err)
	}
	defer rows.Close()

	var targets []rankArticleState
	for rows.Next() {
		var target rankArticleState
		if err := rows.Scan(&target.id, &target.feedID, &target.publishedAt); err != nil {
			return nil, fmt.Errorf("rank: scan target: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rank: read targets: %w", err)
	}
	return targets, nil
}

func (r *Ranker) loadClusterContext(ctx context.Context, articleIDs []int64) (map[int64]int64, map[int64]int, error) {
	d := r.pool.Dialect()
	rows, err := r.pool.Query(ctx, `
		SELECT sca.article_id, sca.cluster_id, sc.distinct_feed_count
		FROM story_cluster_articles sca
		JOIN story_clusters sc ON sc.id = sca.cluster_id
		WHERE `+d.InArray("sca.article_id", d.Cast("$1", "bigint[]")), articleIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("rank: load cluster membership: %w", err)
	}
	defer rows.Close()

	clusterByArticle := make(map[int64]int64, len(articleIDs))
	feedsByCluster := make(map[int64]int, len(articleIDs))
	for rows.Next() {
		var articleID, clusterID int64
		var distinctFeeds int
		if err := rows.Scan(&articleID, &clusterID, &distinctFeeds); err != nil {
			return nil, nil, fmt.Errorf("rank: scan cluster membership: %w", err)
		}
		clusterByArticle[articleID] = clusterID
		feedsByCluster[clusterID] = distinctFeeds
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("rank: read cluster membership: %w", err)
	}
	return clusterByArticle, feedsByCluster, nil
}

func (r *Ranker) loadExplicitFeedback(ctx context.Context, articleIDs, clusterIDs []int64) (map[int64]int16, map[int64]int16, error) {
	articleVotes, err := r.loadVotes(ctx, "article", articleIDs)
	if err != nil {
		return nil, nil, err
	}
	clusterVotes, err := r.loadVotes(ctx, "cluster", clusterIDs)
	if err != nil {
		return nil, nil, err
	}
	return articleVotes, clusterVotes, nil
}

func (r *Ranker) loadVotes(ctx context.Context, targetType string, targetIDs []int64) (map[int64]int16, error) {
	votes := make(map[int64]int16, len(targetIDs))
	if len(targetIDs) == 0 {
		return votes, nil
	}
	d := r.pool.Dialect()
	rows, err := r.pool.Query(ctx, `
		SELECT target_id, value
		FROM feedback
		WHERE target_type = $1 AND `+d.InArray("target_id", d.Cast("$2", "bigint[]")), targetType, targetIDs)
	if err != nil {
		return nil, fmt.Errorf("rank: load %s feedback: %w", targetType, err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var value int16
		if err := rows.Scan(&id, &value); err != nil {
			return nil, fmt.Errorf("rank: scan %s feedback: %w", targetType, err)
		}
		votes[id] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rank: read %s feedback: %w", targetType, err)
	}
	return votes, nil
}

func (r *Ranker) loadTopicScores(ctx context.Context, articleIDs []int64) (map[int64]float64, error) {
	// SQLite needs no casts: confidence is a REAL column, so the products
	// and sums are already floating point.
	d := r.pool.Dialect()
	confidence := d.Cast("at.confidence", "float8")
	rows, err := r.pool.Query(ctx, `
		SELECT at.article_id,
		       COALESCE(
		           SUM(`+d.Cast("f.value", "float8")+` * `+confidence+`) /
		           NULLIF(SUM(`+confidence+`), 0),
		           0)
		FROM article_topics at
		JOIN feedback f ON f.target_type = 'topic' AND f.target_id = at.topic_id
		WHERE `+d.InArray("at.article_id", d.Cast("$1", "bigint[]"))+`
		GROUP BY at.article_id`, articleIDs)
	if err != nil {
		return nil, fmt.Errorf("rank: load topic scores: %w", err)
	}
	defer rows.Close()

	scores := make(map[int64]float64)
	for rows.Next() {
		var articleID int64
		var score float64
		if err := rows.Scan(&articleID, &score); err != nil {
			return nil, fmt.Errorf("rank: scan topic score: %w", err)
		}
		scores[articleID] = score
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rank: read topic scores: %w", err)
	}
	return scores, nil
}

func (r *Ranker) loadArticleEmbeddings(ctx context.Context, articleIDs []int64) (map[int64][]float32, error) {
	d := r.pool.Dialect()
	rows, err := r.pool.Query(ctx, `
		SELECT article_id, embedding
		FROM article_embeddings
		WHERE model = $1 AND `+d.InArray("article_id", d.Cast("$2", "bigint[]")), r.embedModel, articleIDs)
	if err != nil {
		return nil, fmt.Errorf("rank: load article embeddings: %w", err)
	}
	defer rows.Close()

	vectors := make(map[int64][]float32, len(articleIDs))
	for rows.Next() {
		var articleID int64
		var vector db.Vector
		if err := rows.Scan(&articleID, &vector); err != nil {
			return nil, fmt.Errorf("rank: scan article embedding: %w", err)
		}
		vectors[articleID] = vector.Slice()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rank: read article embeddings: %w", err)
	}
	return vectors, nil
}

func (r *Ranker) loadFeedbackSources(ctx context.Context) ([]rankFeedbackSource, error) {
	sources := make([]rankFeedbackSource, 0)

	rows, err := r.pool.Query(ctx, `
		SELECT f.value, f.created_at, ae.embedding
		FROM feedback f
		JOIN article_embeddings ae
		  ON ae.article_id = f.target_id AND ae.model = $1
		WHERE f.target_type = 'article'`, r.embedModel)
	if err != nil {
		return nil, fmt.Errorf("rank: load article feedback vectors: %w", err)
	}
	for rows.Next() {
		var source rankFeedbackSource
		var vector db.Vector
		if err := rows.Scan(&source.value, &source.createdAt, &vector); err != nil {
			rows.Close()
			return nil, fmt.Errorf("rank: scan article feedback vector: %w", err)
		}
		source.vector = vector.Slice()
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("rank: read article feedback vectors: %w", err)
	}
	rows.Close()

	rows, err = r.pool.Query(ctx, `
		SELECT f.value, f.created_at, sc.centroid
		FROM feedback f
		JOIN story_clusters sc ON sc.id = f.target_id
		WHERE f.target_type = 'cluster'
		  AND sc.embedding_model = $1
		  AND sc.centroid IS NOT NULL`, r.embedModel)
	if err != nil {
		return nil, fmt.Errorf("rank: load cluster feedback vectors: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var source rankFeedbackSource
		var vector db.Vector
		if err := rows.Scan(&source.value, &source.createdAt, &vector); err != nil {
			return nil, fmt.Errorf("rank: scan cluster feedback vector: %w", err)
		}
		source.vector = vector.Slice()
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rank: read cluster feedback vectors: %w", err)
	}
	return sources, nil
}

// upsertScores writes rows in one transaction, as multi-row INSERTs of up to
// rankUpsertChunkRows rows each.
func (r *Ranker) upsertScores(ctx context.Context, rows []rankScoreRow) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rank: begin article_scores upsert: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for start := 0; start < len(rows); start += rankUpsertChunkRows {
		chunk := rows[start:min(start+rankUpsertChunkRows, len(rows))]
		values := make([]byte, 0, len(chunk)*24)
		args := make([]any, 0, 3*len(chunk))
		for i, row := range chunk {
			if i > 0 {
				values = append(values, ", "...)
			}
			n := 3 * i
			values = fmt.Appendf(values, "($%d, $%d, $%d, now())", n+1, n+2, n+3)
			args = append(args, row.articleID, row.affinity, row.dimmed)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO article_scores (article_id, affinity_score, is_dimmed, updated_at)
			VALUES `+string(values)+`
			ON CONFLICT (article_id) DO UPDATE
			SET affinity_score = EXCLUDED.affinity_score,
			    is_dimmed = EXCLUDED.is_dimmed,
			    updated_at = EXCLUDED.updated_at`, args...); err != nil {
			return fmt.Errorf("rank: upsert article_scores: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rank: commit article_scores upsert: %w", err)
	}
	return nil
}

// rankRecentCutoff returns the timestamp expression for the start of the
// recompute window. Postgres keeps its calendar-day interval arithmetic.
func rankRecentCutoff(d db.Dialect) string {
	if d == db.SQLite {
		return d.AddSeconds("now()", strconv.Itoa(-rankRecentWindowDays*24*60*60))
	}
	return "now() - interval '" + strconv.Itoa(rankRecentWindowDays) + " days'"
}

func rankEmbedScore(target []float32, sources []rankFeedbackSource, now time.Time) float64 {
	if len(target) == 0 {
		return 0
	}

	var positive, negative []rankCandidate
	for _, source := range sources {
		if len(source.vector) != len(target) {
			continue
		}
		sim := rankCosineSimilarity(target, source.vector)
		if sim < rankSimilarityFloor {
			continue
		}
		ageDays := now.Sub(source.createdAt).Hours() / 24
		if ageDays < 0 {
			ageDays = 0
		}
		candidate := rankCandidate{
			sim:          sim,
			contribution: sim * math.Exp(-ageDays/rankFeedbackHalfLifeDays),
		}
		if source.value > 0 {
			positive = append(positive, candidate)
		} else {
			negative = append(negative, candidate)
		}
	}

	sort.Slice(positive, func(i, j int) bool { return positive[i].sim > positive[j].sim })
	sort.Slice(negative, func(i, j int) bool { return negative[i].sim > negative[j].sim })

	return rankMeanTop(positive) - rankMeanTop(negative)
}

func rankMeanTop(candidates []rankCandidate) float64 {
	n := len(candidates)
	if n > rankTopFeedbackSources {
		n = rankTopFeedbackSources
	}
	if n == 0 {
		return 0
	}
	sum := 0.0
	for i := 0; i < n; i++ {
		sum += candidates[i].contribution
	}
	return sum / float64(n)
}

func rankClamp(value float64) float64 {
	if value > 1 {
		return 1
	}
	if value < -1 {
		return -1
	}
	return value
}

func rankCosineSimilarity(a, b []float32) float64 {
	var dot, normA, normB float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
