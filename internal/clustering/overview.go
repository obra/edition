package clustering

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/microcosm-cc/bluemonday"
	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/yuin/goldmark"
)

const storyOverviewExcerptRunes = 1500

const storyOverviewInstructions = `You write clear, neutral journalistic summaries that tell the actual story synthesized from multiple sources.
Return only a JSON object with "headline" and "overview_md" fields.
- headline: a concise, factual, neutral headline of at most 90 characters.
- overview_md: two to four concise Markdown paragraphs that tell the story directly: what happened, concrete facts and technical or practical details, useful context, and why it matters.
Synthesize the strongest factual reporting across all sources into one cohesive narrative, linking sources naturally inline when citing specific details, for example [The Verge](https://example.com/story).
Focus on the story itself, not meta-commentary about how outlets covered it. Do not describe article length, outlet format ("is an aggregator"), or headline framing.
Only mention a difference in perspective briefly (one sentence or short closing note) when sources genuinely disagree on a material fact, claim, or substantive viewpoint.
Write in a clean, direct, neutral journalistic voice. No filler, no hype, and no emdashes.`

// OverviewGenerator renders neutral multi-source overviews for story clusters.
type OverviewGenerator struct {
	pool         db.DB
	llm          model.TextGenerator
	modelName    string
	sanitizeHTML func(string) string
}

// NewOverviewGenerator returns a generator. A nil sanitizer installs the
// default allowlist policy with target="_blank" on fully qualified links.
func NewOverviewGenerator(pool db.DB, llm model.TextGenerator, modelName string, sanitizeHTML func(string) string) *OverviewGenerator {
	if sanitizeHTML == nil {
		policy := bluemonday.UGCPolicy()
		policy.AddTargetBlankToFullyQualifiedLinks(true)
		sanitizeHTML = policy.Sanitize
	}
	return &OverviewGenerator{
		pool:         pool,
		llm:          llm,
		modelName:    modelName,
		sanitizeHTML: sanitizeHTML,
	}
}

type storyOverviewOutput struct {
	Headline   string `json:"headline"`
	OverviewMD string `json:"overview_md"`
}

// GenerateOverview asks the language model for a neutral overview of clusterID
// and persists the sanitized result. It leaves the row untouched on any
// generation or validation error.
func (g *OverviewGenerator) GenerateOverview(ctx context.Context, clusterID int64) error {
	var exists bool
	if err := g.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM story_clusters WHERE id = $1)`,
		clusterID).Scan(&exists); err != nil {
		return fmt.Errorf("load cluster %d: %w", clusterID, err)
	}
	if !exists {
		return fmt.Errorf("cluster %d not found", clusterID)
	}

	rows, err := g.pool.Query(ctx, `
		SELECT f.title, a.published_at, a.title, a.url,
			COALESCE(a.content_text, ''), COALESCE(a.extracted_text, '')
		FROM story_cluster_articles sca
		JOIN articles a ON a.id = sca.article_id
		JOIN feeds f ON f.id = a.feed_id
		WHERE sca.cluster_id = $1
		ORDER BY a.published_at ASC, a.id ASC`, clusterID)
	if err != nil {
		return fmt.Errorf("load members of cluster %d: %w", clusterID, err)
	}

	var input strings.Builder
	first := true
	for rows.Next() {
		var (
			feedTitle     string
			publishedAt   time.Time
			title         string
			articleURL    string
			contentText   string
			extractedText string
		)
		if err := rows.Scan(&feedTitle, &publishedAt, &title, &articleURL,
			&contentText, &extractedText); err != nil {
			rows.Close()
			return fmt.Errorf("scan member of cluster %d: %w", clusterID, err)
		}
		if !first {
			input.WriteString("\n\n")
		}
		first = false
		fmt.Fprintf(&input, "Source: %s\nPublished: %s\nHeadline: %s\nURL: %s\nExcerpt: %s",
			feedTitle,
			publishedAt.UTC().Format(time.RFC3339),
			title,
			articleURL,
			storyPreferredExcerpt(contentText, extractedText, storyOverviewExcerptRunes),
		)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read members of cluster %d: %w", clusterID, err)
	}

	var out storyOverviewOutput
	if err := g.llm.GenerateJSON(ctx, g.modelName, storyOverviewInstructions, input.String(), &out); err != nil {
		return fmt.Errorf("generate overview for cluster %d: %w", clusterID, err)
	}

	headline := strings.TrimSpace(out.Headline)
	overviewMD := strings.TrimSpace(out.OverviewMD)
	if headline == "" {
		return fmt.Errorf("generate overview for cluster %d: empty headline", clusterID)
	}
	if overviewMD == "" {
		return fmt.Errorf("generate overview for cluster %d: empty overview", clusterID)
	}
	headline = storyTruncateRunes(headline, 90)

	var rendered bytes.Buffer
	if err := goldmark.New().Convert([]byte(overviewMD), &rendered); err != nil {
		return fmt.Errorf("render overview for cluster %d: %w", clusterID, err)
	}
	overviewHTML := g.sanitizeHTML(rendered.String())

	if _, err := g.pool.Exec(ctx, `
		UPDATE story_clusters
		SET headline = $2,
			overview_md = $3,
			overview_html = $4,
			overview_article_count = article_count,
			overview_updated_at = now(),
			updated_at = now()
		WHERE id = $1`,
		clusterID, headline, overviewMD, overviewHTML); err != nil {
		return fmt.Errorf("store overview for cluster %d: %w", clusterID, err)
	}
	return nil
}

func storyPreferredExcerpt(contentText, extractedText string, limit int) string {
	return storyTruncateRunes(storyBestBody(contentText, extractedText), limit)
}
