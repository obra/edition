// Package clustering groups embedded articles into tight story clusters and
// generates neutral multi-source overviews for them.
package clustering

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

const (
	storyEmbedTextRunes    = 1500
	storyEmbedShortMaxRune = 850
	storyShortBodyRunes    = 400
)

// ArticleEmbedder embeds article text and enqueues downstream clustering work.
type ArticleEmbedder struct {
	pool      db.DB
	embedder  model.Embedder
	enqueuer  model.JobEnqueuer
	modelName string
}

// NewArticleEmbedder returns an embedder that writes embeddings for modelName.
func NewArticleEmbedder(pool db.DB, embedder model.Embedder, enqueuer model.JobEnqueuer, modelName string) *ArticleEmbedder {
	return &ArticleEmbedder{
		pool:      pool,
		embedder:  embedder,
		enqueuer:  enqueuer,
		modelName: modelName,
	}
}

// EmbedArticle embeds one article and enqueues its follow-up jobs.
func (e *ArticleEmbedder) EmbedArticle(ctx context.Context, articleID int64) error {
	return e.EmbedBatch(ctx, []int64{articleID})
}

// EmbedBatch embeds every article in one Embed call, stores each vector, and
// enqueues one story_cluster and one topic_assign job per article.
func (e *ArticleEmbedder) EmbedBatch(ctx context.Context, articleIDs []int64) error {
	if len(articleIDs) == 0 {
		return nil
	}

	texts := make([]string, len(articleIDs))
	for i, articleID := range articleIDs {
		text, err := storyEmbeddingText(ctx, e.pool, e.modelName, articleID)
		if err != nil {
			return err
		}
		texts[i] = text
	}

	vectors, err := e.embedder.Embed(ctx, e.modelName, texts)
	if err != nil {
		return fmt.Errorf("embed articles: %w", err)
	}
	if len(vectors) != len(texts) {
		return fmt.Errorf("embedder returned %d vectors for %d texts", len(vectors), len(texts))
	}
	for i, vector := range vectors {
		if len(vector) == 0 {
			return fmt.Errorf("embedder returned an empty vector for article %d", articleIDs[i])
		}
	}

	for i, articleID := range articleIDs {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO article_embeddings (article_id, model, dims, embedding)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (article_id, model) DO UPDATE
			SET dims = EXCLUDED.dims,
				embedding = EXCLUDED.embedding,
				created_at = now()`,
			articleID, e.modelName, len(vectors[i]), db.NewVector(vectors[i]),
		); err != nil {
			return fmt.Errorf("store embedding for article %d: %w", articleID, err)
		}

		payload := map[string]any{"article_id": articleID}
		if err := e.enqueuer.Enqueue(ctx, "story_cluster",
			fmt.Sprintf("story_cluster:%d", articleID), payload); err != nil {
			return fmt.Errorf("enqueue story_cluster for article %d: %w", articleID, err)
		}
		if err := e.enqueuer.Enqueue(ctx, "topic_assign",
			fmt.Sprintf("topic_assign:%d", articleID), payload); err != nil {
			return fmt.Errorf("enqueue topic_assign for article %d: %w", articleID, err)
		}
	}
	return nil
}

func storyEmbeddingText(ctx context.Context, pool db.DB, modelName string, articleID int64) (string, error) {
	var (
		title         string
		contentText   string
		extractedText string
	)
	err := pool.QueryRow(ctx, `
		SELECT title, COALESCE(content_text, ''), COALESCE(extracted_text, '')
		FROM articles
		WHERE id = $1`, articleID).Scan(&title, &contentText, &extractedText)
	if errors.Is(err, db.ErrNoRows) {
		return "", fmt.Errorf("article %d not found", articleID)
	}
	if err != nil {
		return "", fmt.Errorf("load article %d: %w", articleID, err)
	}

	return formatEmbeddingInput(modelName, title, contentText, extractedText), nil
}

// formatEmbeddingInput builds the title + best-body text for embedding,
// respecting 512-token context ceilings on models like emb-nomic-moe and
// emb-granite while preserving 1500-rune bodies for longer-context models.
func formatEmbeddingInput(modelName, title, contentText, extractedText string) string {
	body := storyBestBody(contentText, extractedText)
	lower := strings.ToLower(strings.TrimSpace(modelName))
	if strings.Contains(lower, "nomic-moe") || strings.Contains(lower, "granite") {
		combined := strings.TrimSpace(title)
		if body != "" {
			combined = combined + "\n" + body
		}
		return storyTruncateRunes(combined, storyEmbedShortMaxRune)
	}
	body = storyTruncateRunes(body, storyEmbedTextRunes)
	return title + "\n" + body
}

// storyBestBody prefers substantive content text, supplementing it with
// extracted text when the feed content is short or missing.
func storyBestBody(contentText, extractedText string) string {
	body := strings.TrimSpace(contentText)
	if len([]rune(body)) >= storyShortBodyRunes {
		return body
	}
	extracted := strings.TrimSpace(extractedText)
	if extracted == "" {
		return body
	}
	if body == "" {
		return extracted
	}
	return strings.TrimSpace(body + "\n" + extracted)
}

func storyTruncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}
