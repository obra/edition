package feeds

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codeberg.org/readeck/go-readability/v2"

	"github.com/obra/edition/internal/db"
)

const (
	hydrateTextThreshold = 400
	hydrateTimeout       = 10 * time.Second
	hydrateMaxBodyBytes  = 5 << 20
	hydrateUserAgent     = "Edition/1.0"
)

// Hydrator fetches the readable article behind a feed entry and stores the
// extracted HTML and text alongside it.
type Hydrator struct {
	pool   db.DB
	client *http.Client
}

// NewHydrator builds a Hydrator that uses pool for article storage and
// httpClient for fetches. A nil httpClient uses http.DefaultClient.
func NewHydrator(pool db.DB, httpClient *http.Client) *Hydrator {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Hydrator{pool: pool, client: httpClient}
}

// ShouldHydrateText reports whether feed content is too short to read on its
// own and is therefore worth fetching from its web page.
func ShouldHydrateText(contentText string) bool {
	return len(strings.TrimSpace(contentText)) < hydrateTextThreshold
}

// ShouldHydrate reports whether a feed entry is too short to read on its own
// and is therefore worth fetching from its web page.
func (h *Hydrator) ShouldHydrate(contentText string) bool {
	return ShouldHydrateText(contentText)
}

// TargetURL picks the URL to hydrate. Linkblog and aggregator entries often
// carry a primary external link, so the first non-empty linked URL wins over
// the article's own URL.
func (h *Hydrator) TargetURL(articleURL string, linkedURLs []string) string {
	for _, linkedURL := range linkedURLs {
		if linkedURL != "" {
			return linkedURL
		}
	}
	return articleURL
}

// HydrateArticle fetches and extracts readable content for one article. Fetch,
// HTTP status, content type, and extraction problems mark the article failed
// without returning an error; only storage errors are reported.
func (h *Hydrator) HydrateArticle(ctx context.Context, articleID int64) error {
	var articleURL string
	var linkedURLs []string
	var contentText sql.NullString
	err := h.pool.QueryRow(ctx,
		`SELECT url, linked_urls, content_text FROM articles WHERE id = $1`,
		articleID,
	).Scan(&articleURL, &linkedURLs, &contentText)
	if err != nil {
		return err
	}

	target := h.TargetURL(articleURL, linkedURLs)
	cleanHTML, plainText, ok := h.fetchReadable(ctx, target)
	if !ok {
		_, err = h.pool.Exec(ctx,
			`UPDATE articles SET extraction_status = 'failed' WHERE id = $1`,
			articleID)
		return err
	}

	_, err = h.pool.Exec(ctx, `
		UPDATE articles
		SET extracted_html = $1, extracted_text = $2, extraction_status = 'ok'
		WHERE id = $3`,
		cleanHTML, plainText, articleID)
	return err
}

// fetchReadable returns sanitized HTML and plain text, or ok=false when the
// page cannot be fetched or has no readable content.
func (h *Hydrator) fetchReadable(ctx context.Context, target string) (cleanHTML string, plainText string, ok bool) {
	requestCtx, cancel := context.WithTimeout(ctx, hydrateTimeout)
	defer cancel()

	parsedTarget, err := url.Parse(target)
	if err != nil || parsedTarget.Scheme == "" || parsedTarget.Host == "" {
		return "", "", false
	}

	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		return "", "", false
	}
	request.Header.Set("User-Agent", hydrateUserAgent)

	response, err := h.client.Do(request)
	if err != nil {
		return "", "", false
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return "", "", false
	}
	if !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "html") {
		return "", "", false
	}

	article, err := readability.FromReader(io.LimitReader(response.Body, hydrateMaxBodyBytes), parsedTarget)
	if err != nil {
		return "", "", false
	}

	var rendered bytes.Buffer
	if err := article.RenderHTML(&rendered); err != nil {
		return "", "", false
	}

	cleanHTML, plainText = SanitizeHTML(rendered.String())
	if strings.TrimSpace(plainText) == "" {
		return "", "", false
	}
	return cleanHTML, plainText, true
}
