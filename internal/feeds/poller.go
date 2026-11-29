package feeds

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mmcdole/gofeed"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
)

const (
	pollRequestTimeout     = 30 * time.Second
	pollMaxBodyBytes       = 10 << 20
	pollUserAgent          = "Edition/1.0"
	pollRunInterval        = 30 * time.Second
	pollActiveIntervalSec  = 900
	pollMinIdleIntervalSec = 1800
	pollMaxIdleIntervalSec = 7200
	pollErrorBaseSeconds   = 15 * 60
	pollErrorMaxSeconds    = 24 * 60 * 60
)

// Poller fetches due feeds, stores new articles, and enqueues the hydration or
// embedding jobs that follow an insert.
type Poller struct {
	pool     db.DB
	client   *http.Client
	enqueuer model.JobEnqueuer
	workers  int
}

// NewPoller builds a Poller that stores state in pool and fetches feeds with
// httpClient. A nil httpClient uses http.DefaultClient, a nil enqueuer skips
// job enqueueing, and workers <= 0 is treated as 1.
func NewPoller(pool db.DB, httpClient *http.Client, enqueuer model.JobEnqueuer, workers int) *Poller {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if workers <= 0 {
		workers = 1
	}
	return &Poller{pool: pool, client: httpClient, enqueuer: enqueuer, workers: workers}
}

var _ model.FeedPollerTrigger = (*Poller)(nil)

// pollFeed is the feed state one poll needs before making a request.
type pollFeed struct {
	url             string
	etag            sql.NullString
	lastModified    sql.NullString
	pollIntervalSec int
	errorCount      int
}

// PollFeedNow polls one feed once. Fetch, HTTP status, parse, and enqueue
// failures are recorded in the feeds row; only database errors are returned.
func (p *Poller) PollFeedNow(ctx context.Context, feedID int64) error {
	var feed pollFeed
	err := p.pool.QueryRow(ctx, `
		SELECT url, etag, last_modified, poll_interval_sec, error_count
		FROM feeds
		WHERE id = $1`, feedID,
	).Scan(&feed.url, &feed.etag, &feed.lastModified, &feed.pollIntervalSec, &feed.errorCount)
	if err != nil {
		return fmt.Errorf("load feed %d: %w", feedID, err)
	}

	requestCtx, cancel := context.WithTimeout(ctx, pollRequestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, feed.url, nil)
	if err != nil {
		return p.recordPollFailure(ctx, feedID, feed.errorCount, pollerShortError(err))
	}
	request.Header.Set("User-Agent", pollUserAgent)
	if feed.etag.Valid && feed.etag.String != "" {
		request.Header.Set("If-None-Match", feed.etag.String)
	}
	if feed.lastModified.Valid && feed.lastModified.String != "" {
		request.Header.Set("If-Modified-Since", feed.lastModified.String)
	}

	response, err := p.client.Do(request)
	if err != nil {
		return p.recordPollFailure(ctx, feedID, feed.errorCount,
			pollerShortError(fmt.Errorf("fetch feed: %w", err)))
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusNotModified:
		_, err := p.pool.Exec(ctx, `
			UPDATE feeds
			SET last_polled_at = now(),
			    next_poll_at = `+p.pool.Dialect().AddSeconds("now()", "poll_interval_sec")+`,
			    error_count = 0,
			    last_error = NULL
			WHERE id = $1`, feedID)
		if err != nil {
			return fmt.Errorf("record not-modified feed %d: %w", feedID, err)
		}
		return nil
	case http.StatusOK:
	default:
		return p.recordPollFailure(ctx, feedID, feed.errorCount,
			fmt.Sprintf("HTTP %d", response.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, pollMaxBodyBytes))
	if err != nil {
		return p.recordPollFailure(ctx, feedID, feed.errorCount,
			pollerShortError(fmt.Errorf("read feed: %w", err)))
	}

	parsed, err := gofeed.NewParser().Parse(bytes.NewReader(body))
	if err != nil {
		return p.recordPollFailure(ctx, feedID, feed.errorCount,
			pollerShortError(fmt.Errorf("parse feed: %w", err)))
	}

	newArticles := make([]pollNewArticle, 0, len(parsed.Items))
	for _, item := range parsed.Items {
		article, inserted, err := p.insertArticle(ctx, feedID, feed.url, parsed.Link, item)
		if err != nil {
			return err
		}
		if inserted {
			newArticles = append(newArticles, article)
		}
	}

	newInterval := pollerNextInterval(feed.pollIntervalSec, len(newArticles) > 0)
	d := p.pool.Dialect()
	_, err = p.pool.Exec(ctx, `
		UPDATE feeds
		SET etag = $2,
		    last_modified = $3,
		    title = CASE
		        WHEN $4 <> ''
		         AND COALESCE(NULLIF(TRIM(title), ''), url) = url
		        THEN $4
		        ELSE title
		    END,
		    site_url = CASE WHEN $5 <> '' THEN $5 ELSE site_url END,
		    poll_interval_sec = $6,
		    next_poll_at = `+d.AddSeconds("now()", d.Cast("$7", "double precision"))+`,
		    last_polled_at = now(),
		    error_count = 0,
		    last_error = NULL
		WHERE id = $1`,
		feedID,
		response.Header.Get("ETag"),
		response.Header.Get("Last-Modified"),
		parsed.Title,
		parsed.Link,
		newInterval,
		float64(newInterval),
	)
	if err != nil {
		return fmt.Errorf("update feed %d: %w", feedID, err)
	}

	if p.enqueuer != nil {
		for _, article := range newArticles {
			kind := "embed"
			if ShouldHydrateText(article.contentText) {
				kind = "hydrate"
			}
			dedupeKey := fmt.Sprintf("%s:%d", kind, article.id)
			payload := map[string]int64{"article_id": article.id}
			if err := p.enqueuer.Enqueue(ctx, kind, dedupeKey, payload); err != nil {
				return fmt.Errorf("enqueue %s job for article %d: %w", kind, article.id, err)
			}
		}
	}

	return nil
}

// Run polls due feeds immediately and then every 30 seconds, spreading each
// round across the configured workers. It returns ctx.Err() after cancellation.
func (p *Poller) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ticker := time.NewTicker(pollRunInterval)
	defer ticker.Stop()

	p.pollDueFeeds(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			p.pollDueFeeds(ctx)
		}
	}
}

// pollDueFeeds polls every unpaused feed that is due now and waits for the
// round to finish before returning.
func (p *Poller) pollDueFeeds(ctx context.Context) {
	rows, err := p.pool.Query(ctx, `
		SELECT id FROM feeds
		WHERE paused = false AND (next_poll_at IS NULL OR next_poll_at <= now())
		ORDER BY id`)
	if err != nil {
		pollerLogError(ctx, "select due feeds", err)
		return
	}
	defer rows.Close()

	feedIDs := []int64{}
	for rows.Next() {
		var feedID int64
		if err := rows.Scan(&feedID); err != nil {
			pollerLogError(ctx, "scan due feed id", err)
			return
		}
		feedIDs = append(feedIDs, feedID)
	}
	if err := rows.Err(); err != nil {
		pollerLogError(ctx, "read due feed ids", err)
		return
	}

	semaphore := make(chan struct{}, p.workers)
	var wg sync.WaitGroup
	for _, feedID := range feedIDs {
		select {
		case semaphore <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(feedID int64) {
			defer wg.Done()
			defer func() { <-semaphore }()
			if err := p.PollFeedNow(ctx, feedID); err != nil {
				pollerLogError(ctx, "poll feed", err, "feed_id", feedID)
			}
		}(feedID)
	}
	wg.Wait()
}

// pollNewArticle is one inserted article that still needs a follow-up job.
type pollNewArticle struct {
	id          int64
	contentText string
}

// insertArticle maps one feed item to an article row, inserting it unless the
// feed already has an article with the same GUID.
func (p *Poller) insertArticle(ctx context.Context, feedID int64, feedURL string, feedLink string, item *gofeed.Item) (pollNewArticle, bool, error) {
	contentRaw := item.Content
	if contentRaw == "" {
		contentRaw = item.Description
	}
	contentHTML, contentText := SanitizeHTML(contentRaw)

	articleURL := SafeHTTPURL(item.Link)
	if articleURL == "" {
		articleURL = SafeHTTPURL(feedLink)
	}
	if articleURL == "" {
		articleURL = SafeHTTPURL(feedURL)
	}

	guid := item.GUID
	if guid == "" {
		guid = item.Link
	}
	if guid == "" {
		sum := sha256.Sum256([]byte(item.Title + "\x00" + item.Link + "\x00" + contentRaw))
		guid = hex.EncodeToString(sum[:])
	}

	title := item.Title
	if title == "" {
		title = "(untitled)"
	}

	var publishedAt *time.Time
	switch {
	case item.PublishedParsed != nil:
		publishedAt = item.PublishedParsed
	case item.UpdatedParsed != nil:
		publishedAt = item.UpdatedParsed
	}

	author := sql.NullString{}
	if name := pollerAuthorName(item); name != "" {
		author = sql.NullString{String: name, Valid: true}
	}

	var articleID int64
	err := p.pool.QueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, canonical_url, linked_urls, title, author, content_html, content_text, published_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, COALESCE($10, now()))
		ON CONFLICT (feed_id, guid) DO NOTHING
		RETURNING id`,
		feedID,
		guid,
		articleURL,
		CanonicalizeURL(articleURL),
		ExtractLinkedURLs(articleURL, contentHTML),
		title,
		author,
		contentHTML,
		contentText,
		publishedAt,
	).Scan(&articleID)
	if errors.Is(err, db.ErrNoRows) {
		return pollNewArticle{}, false, nil
	}
	if err != nil {
		return pollNewArticle{}, false, fmt.Errorf("insert article %q: %w", guid, err)
	}
	return pollNewArticle{id: articleID, contentText: contentText}, true, nil
}

// recordPollFailure increments the feed's error count and schedules the next
// poll after an exponential backoff capped at 24 hours.
func (p *Poller) recordPollFailure(ctx context.Context, feedID int64, errorCount int, message string) error {
	backoffSeconds := pollerErrorBackoffSeconds(errorCount + 1)
	d := p.pool.Dialect()
	_, err := p.pool.Exec(ctx, `
		UPDATE feeds
		SET last_polled_at = now(),
		    error_count = error_count + 1,
		    last_error = $2,
		    next_poll_at = `+d.AddSeconds("now()", d.Cast("$3", "double precision"))+`
		WHERE id = $1`, feedID, message, backoffSeconds)
	if err != nil {
		return fmt.Errorf("record feed %d poll failure: %w", feedID, err)
	}
	return nil
}

// pollerErrorBackoffSeconds returns the delay before the next poll after the
// given number of consecutive errors: 15 minutes doubled per error, capped at
// 24 hours.
func pollerErrorBackoffSeconds(errorCount int) int {
	if errorCount < 1 {
		errorCount = 1
	}
	backoff := pollErrorBaseSeconds
	for i := 1; i < errorCount && backoff < pollErrorMaxSeconds; i++ {
		backoff *= 2
	}
	if backoff > pollErrorMaxSeconds {
		backoff = pollErrorMaxSeconds
	}
	return backoff
}

// pollerNextInterval picks the next poll interval: 15 minutes after a poll
// that inserted articles, otherwise the current interval doubled and clamped
// between 30 minutes and 2 hours.
func pollerNextInterval(currentSec int, inserted bool) int {
	if inserted {
		return pollActiveIntervalSec
	}
	next := currentSec * 2
	if next < pollMinIdleIntervalSec {
		next = pollMinIdleIntervalSec
	}
	if next > pollMaxIdleIntervalSec {
		next = pollMaxIdleIntervalSec
	}
	return next
}

// pollerAuthorName returns the first author name carried by an item.
func pollerAuthorName(item *gofeed.Item) string {
	for _, author := range item.Authors {
		if author != nil && author.Name != "" {
			return author.Name
		}
	}
	if item.Author != nil {
		return item.Author.Name
	}
	return ""
}

// pollerShortError flattens an error into one line capped at 200 bytes so
// feeds.last_error stays readable. ToValidUTF8 avoids cutting a rune in half.
func pollerShortError(err error) string {
	const limit = 200
	message := err.Error()
	if len(message) <= limit {
		return message
	}
	return strings.ToValidUTF8(message[:limit], "") + "..."
}

// pollerLogError reports a background poll failure unless it was caused by
// shutdown.
func pollerLogError(ctx context.Context, message string, err error, args ...any) {
	if ctx.Err() != nil {
		return
	}
	slog.Error(message, append([]any{"error", err}, args...)...)
}
