package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/obra/edition/internal/api"
	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/service"
)

const (
	apiTestIndexMarker = "edition-api-spa-index"
	apiTestIndexHTML   = `<!doctype html><html><body><div id="root">` + apiTestIndexMarker + `</div></body></html>`
)

// recordingDiscoverer records discovery calls and returns fixed results.
type recordingDiscoverer struct {
	mu    sync.Mutex
	feeds []model.DiscoveredFeed
	err   error
	calls int
}

func (d *recordingDiscoverer) Discover(ctx context.Context, rawURL string) ([]model.DiscoveredFeed, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.feeds, d.err
}

func (d *recordingDiscoverer) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// recordingPoller records the feeds a create triggers without blocking the
// service's detached polling goroutine.
type recordingPoller struct {
	mu    sync.Mutex
	calls []int64
}

func (p *recordingPoller) PollFeedNow(ctx context.Context, feedID int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, feedID)
	return nil
}

// sqlRanker is a small real-SQL model.ScoreRecomputer. It derives each
// article's affinity from explicit feedback in priority order: a direct
// article vote, then its cluster's vote, then the average of its topic votes.
// Articles are dimmed when the resulting affinity is <= -0.35.
type sqlRanker struct {
	db *db.DB
}

var _ model.ScoreRecomputer = (*sqlRanker)(nil)

func (r *sqlRanker) RecomputeRecent(ctx context.Context) error {
	// SQLite's parser needs a WHERE clause on an INSERT ... SELECT before
	// ON CONFLICT, or it reads ON as the ON clause of a join.
	if _, err := r.db.Exec(ctx, `
		WITH scored AS (
			SELECT a.id AS article_id,
				COALESCE(
					(SELECT CAST(fb.value AS REAL)
					   FROM feedback fb
					  WHERE fb.target_type = 'article' AND fb.target_id = a.id),
					(SELECT CAST(fb.value AS REAL)
					   FROM story_cluster_articles sca
					   JOIN feedback fb
					     ON fb.target_type = 'cluster' AND fb.target_id = sca.cluster_id
					  WHERE sca.article_id = a.id),
					(SELECT avg(fb.value)
					   FROM article_topics at
					   JOIN feedback fb
					     ON fb.target_type = 'topic' AND fb.target_id = at.topic_id
					  WHERE at.article_id = a.id),
					0
				) AS affinity
			FROM articles a
		)
		INSERT INTO article_scores (article_id, affinity_score, is_dimmed, updated_at)
		SELECT article_id, affinity, affinity <= -0.35, ? FROM scored
		WHERE true
		ON CONFLICT (article_id) DO UPDATE
		SET affinity_score = excluded.affinity_score,
		    is_dimmed = excluded.is_dimmed,
		    updated_at = excluded.updated_at`,
		db.FormatTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("recompute article scores: %w", err)
	}
	return nil
}

// OPML 2.0 document shapes used by the real-SQL test codec.
type apiOPMLDocument struct {
	XMLName xml.Name        `xml:"opml"`
	Version string          `xml:"version,attr"`
	Head    apiOPMLHead     `xml:"head"`
	Body    apiOPMLOutlines `xml:"body"`
}

type apiOPMLHead struct {
	Title string `xml:"title"`
}

type apiOPMLOutlines struct {
	Outlines []apiOPMLOutline `xml:"outline"`
}

type apiOPMLOutline struct {
	Text     string           `xml:"text,attr"`
	Title    string           `xml:"title,attr,omitempty"`
	Type     string           `xml:"type,attr,omitempty"`
	XMLURL   string           `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string           `xml:"htmlUrl,attr,omitempty"`
	Children []apiOPMLOutline `xml:"outline"`
}

// sqlOPMLCodec implements model.OPMLCodec by parsing and writing OPML 2.0 XML
// and reading/writing the feeds table through SQL.
type sqlOPMLCodec struct {
	db *db.DB
}

var _ model.OPMLCodec = (*sqlOPMLCodec)(nil)

func (c *sqlOPMLCodec) ImportOPML(ctx context.Context, r io.Reader) (int, error) {
	payload, err := io.ReadAll(r)
	if err != nil {
		return 0, fmt.Errorf("read OPML: %w", err)
	}
	var doc apiOPMLDocument
	if err := xml.Unmarshal(payload, &doc); err != nil {
		return 0, fmt.Errorf("parse OPML: %w", err)
	}

	imported := 0
	var walk func([]apiOPMLOutline) error
	walk = func(outlines []apiOPMLOutline) error {
		for _, outline := range outlines {
			if outline.XMLURL != "" {
				title := outline.Title
				if title == "" {
					title = outline.Text
				}
				if title == "" {
					title = outline.XMLURL
				}
				tag, err := c.db.Exec(ctx, `
					INSERT INTO feeds (kind, url, title) VALUES ('rss', ?, ?)
					ON CONFLICT (url) DO NOTHING`, outline.XMLURL, title)
				if err != nil {
					return fmt.Errorf("import feed %q: %w", outline.XMLURL, err)
				}
				affected, err := tag.RowsAffected()
				if err != nil {
					return fmt.Errorf("count imported feed %q: %w", outline.XMLURL, err)
				}
				imported += int(affected)
			}
			if err := walk(outline.Children); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(doc.Body.Outlines); err != nil {
		return 0, err
	}
	return imported, nil
}

func (c *sqlOPMLCodec) ExportOPML(ctx context.Context, w io.Writer) error {
	rows, err := c.db.Query(ctx, `SELECT url, title FROM feeds WHERE kind != 'manual' AND unsubscribed_at IS NULL ORDER BY lower(title), id`)
	if err != nil {
		return fmt.Errorf("query OPML feeds: %w", err)
	}
	defer rows.Close()

	doc := apiOPMLDocument{Version: "2.0"}
	doc.Head.Title = "Edition feeds"
	for rows.Next() {
		var url, title string
		if err := rows.Scan(&url, &title); err != nil {
			return fmt.Errorf("scan OPML feed: %w", err)
		}
		doc.Body.Outlines = append(doc.Body.Outlines, apiOPMLOutline{
			Text:   title,
			Title:  title,
			Type:   "rss",
			XMLURL: url,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate OPML feeds: %w", err)
	}

	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	encoder := xml.NewEncoder(w)
	encoder.Indent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return fmt.Errorf("encode OPML: %w", err)
	}
	return encoder.Flush()
}

// apiTestApp wires a real SQLite schema, real services, and a real HTTP
// server behind the router under test.
type apiTestApp struct {
	db         *db.DB
	server     *httptest.Server
	client     *http.Client
	discoverer *recordingDiscoverer
	poller     *recordingPoller
}

func newAPITestApp(t *testing.T, auth *api.AuthManager) *apiTestApp {
	t.Helper()

	d := db.NewTestDB(t)
	discoverer := &recordingDiscoverer{feeds: []model.DiscoveredFeed{
		{URL: "https://discover.example/feed.xml", Title: "Discovered Feed", Type: "rss"},
	}}
	poller := &recordingPoller{}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookie jar: %v", err)
	}

	router := api.NewRouter(api.RouterDeps{
		Auth:      auth,
		Stream:    service.NewStreamService(d),
		Mutations: service.NewMutationService(d, &sqlRanker{db: d}),
		Feeds:     service.NewFeedService(d, discoverer, poller, &sqlOPMLCodec{db: d}),
		Topics:    service.NewTopicService(d, nil),
		SPAFS: fstest.MapFS{
			"index.html": &fstest.MapFile{Data: []byte(apiTestIndexHTML)},
		},
	})

	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	return &apiTestApp{
		db:         d,
		server:     server,
		client:     &http.Client{Jar: jar},
		discoverer: discoverer,
		poller:     poller,
	}
}

func (a *apiTestApp) request(t *testing.T, method, path, contentType string, body []byte) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, a.server.URL+path, reader)
	if err != nil {
		t.Fatalf("build %s %s request: %v", method, path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatalf("send %s %s: %v", method, path, err)
	}
	return resp
}

func (a *apiTestApp) requestJSON(t *testing.T, method, path string, payload any) *http.Response {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal %s %s payload: %v", method, path, err)
		}
	}
	return a.request(t, method, path, "application/json", body)
}

func (a *apiTestApp) getJSON(t *testing.T, path string, wantStatus int, out any) {
	t.Helper()
	decodeAPIResponse(t, a.request(t, http.MethodGet, path, "", nil), wantStatus, out)
}

func readAPIResponse(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s response: %v", resp.Request.Method, resp.Request.URL, err)
	}
	return payload
}

func decodeAPIResponse(t *testing.T, resp *http.Response, wantStatus int, out any) {
	t.Helper()
	payload := readAPIResponse(t, resp)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body = %q",
			resp.Request.Method, resp.Request.URL, resp.StatusCode, wantStatus, payload)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("%s %s Content-Type = %q, want application/json", resp.Request.Method, resp.Request.URL, ct)
	}
	if out != nil {
		if err := json.Unmarshal(payload, out); err != nil {
			t.Fatalf("decode %s %s response %q: %v", resp.Request.Method, resp.Request.URL, payload, err)
		}
	}
}

// decodeAPIError asserts a JSON error response and returns its message.
func decodeAPIError(t *testing.T, resp *http.Response, wantStatus int) string {
	t.Helper()
	payload := readAPIResponse(t, resp)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status = %d, want %d; body = %q",
			resp.Request.Method, resp.Request.URL, resp.StatusCode, wantStatus, payload)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("%s %s Content-Type = %q, want application/json", resp.Request.Method, resp.Request.URL, ct)
	}
	var body map[string]string
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("decode error response %q: %v", payload, err)
	}
	return body["error"]
}

func (a *apiTestApp) seedFeed(t *testing.T, ctx context.Context, url, title string) int64 {
	t.Helper()
	var id int64
	if err := a.db.WriteQueryRow(ctx,
		`INSERT INTO feeds (kind, url, title) VALUES ('rss', ?, ?) RETURNING id`,
		url, title).Scan(&id); err != nil {
		t.Fatalf("seed feed %q: %v", url, err)
	}
	return id
}

func (a *apiTestApp) seedArticle(t *testing.T, ctx context.Context, feedID int64, guid string, publishedAt time.Time, isRead bool) int64 {
	t.Helper()
	var id int64
	if err := a.db.WriteQueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, title, published_at, is_read, read_at)
		VALUES (?, ?, ?, ?, ?, ?, CASE WHEN ? THEN ? ELSE NULL END)
		RETURNING id`,
		feedID, guid, "https://api.example/articles/"+guid, "Article "+guid,
		db.FormatTime(publishedAt), isRead, isRead, db.FormatTime(time.Now().UTC())).Scan(&id); err != nil {
		t.Fatalf("seed article %q: %v", guid, err)
	}
	return id
}

func (a *apiTestApp) seedTopic(t *testing.T, ctx context.Context, slug, name string) int64 {
	t.Helper()
	var id int64
	if err := a.db.WriteQueryRow(ctx,
		`INSERT INTO topics (slug, name, description) VALUES (?, ?, ?) RETURNING id`,
		slug, name, name+" description").Scan(&id); err != nil {
		t.Fatalf("seed topic %q: %v", slug, err)
	}
	return id
}

func (a *apiTestApp) seedCluster(t *testing.T, ctx context.Context, headline string, memberIDs ...int64) int64 {
	t.Helper()
	now := time.Now().UTC()
	var id int64
	if err := a.db.WriteQueryRow(ctx, `
		INSERT INTO story_clusters (headline, overview_html, first_published_at, last_published_at, article_count)
		VALUES (?, ?, ?, ?, ?)
		RETURNING id`,
		headline, "<p>"+headline+"</p>",
		db.FormatTime(now.Add(-3*time.Hour)), db.FormatTime(now.Add(-time.Hour)),
		len(memberIDs)).Scan(&id); err != nil {
		t.Fatalf("seed cluster %q: %v", headline, err)
	}
	for _, articleID := range memberIDs {
		if _, err := a.db.Exec(ctx,
			`INSERT INTO story_cluster_articles (cluster_id, article_id) VALUES (?, ?)`,
			id, articleID); err != nil {
			t.Fatalf("add article %d to cluster %d: %v", articleID, id, err)
		}
	}
	return id
}

func (a *apiTestApp) assignTopic(t *testing.T, ctx context.Context, articleID, topicID int64) {
	t.Helper()
	if _, err := a.db.Exec(ctx,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES (?, ?, 0.9)`,
		articleID, topicID); err != nil {
		t.Fatalf("assign article %d to topic %d: %v", articleID, topicID, err)
	}
}

func (a *apiTestApp) rawFeedUnread(t *testing.T, ctx context.Context, feedID int64) int {
	t.Helper()
	var count int
	if err := a.db.QueryRow(ctx,
		`SELECT count(*) FROM articles WHERE feed_id = ? AND NOT is_read`,
		feedID).Scan(&count); err != nil {
		t.Fatalf("count raw unread for feed %d: %v", feedID, err)
	}
	return count
}

func findSidebarTopic(t *testing.T, sidebar model.SidebarData, id int64) model.SidebarTopic {
	t.Helper()
	for _, topic := range sidebar.Topics {
		if topic.ID == id {
			return topic
		}
	}
	t.Fatalf("sidebar topic %d not found in %+v", id, sidebar.Topics)
	return model.SidebarTopic{}
}

func findSidebarFeed(t *testing.T, sidebar model.SidebarData, id int64) model.SidebarFeed {
	t.Helper()
	for _, feed := range sidebar.Feeds {
		if feed.ID == id {
			return feed
		}
	}
	t.Fatalf("sidebar feed %d not found in %+v", id, sidebar.Feeds)
	return model.SidebarFeed{}
}

func findStreamItem(t *testing.T, page model.StreamPage, kind string, id int64) model.StreamItem {
	t.Helper()
	for _, item := range page.Items {
		if item.Kind == kind && item.ID == id {
			return item
		}
	}
	t.Fatalf("%s item %d not found in %+v", kind, id, page.Items)
	return model.StreamItem{}
}

func requireStreamIDs(t *testing.T, page model.StreamPage, want []int64) {
	t.Helper()
	got := make([]int64, 0, len(page.Items))
	for _, item := range page.Items {
		got = append(got, item.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stream item IDs = %v, want %v", got, want)
	}
}

// TestAPISharedReadStateAcrossTopicAndFeed is Review Focus #4: marking a
// cluster read through the API must clear every member article so shared
// topic and feed unread counts drop everywhere the cluster appeared.
func TestAPISharedReadStateAcrossTopicAndFeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	app := newAPITestApp(t, nil)

	feedA := app.seedFeed(t, ctx, "https://api-cluster-a.example/feed.xml", "Cluster Feed A")
	feedB := app.seedFeed(t, ctx, "https://api-cluster-b.example/feed.xml", "Cluster Feed B")
	feedC := app.seedFeed(t, ctx, "https://api-cluster-c.example/feed.xml", "Cluster Feed C")
	feedD := app.seedFeed(t, ctx, "https://api-cluster-d.example/feed.xml", "Standalone Feed")
	topicOne := app.seedTopic(t, ctx, "api-topic-one", "API Topic One")
	topicTwo := app.seedTopic(t, ctx, "api-topic-two", "API Topic Two")

	now := time.Now().UTC()
	articleA := app.seedArticle(t, ctx, feedA, "api-shared-a", now.Add(-3*time.Hour), false)
	articleB := app.seedArticle(t, ctx, feedB, "api-shared-b", now.Add(-2*time.Hour), false)
	articleC := app.seedArticle(t, ctx, feedC, "api-shared-c", now.Add(-time.Hour), false)
	standalone := app.seedArticle(t, ctx, feedD, "api-standalone", now.Add(-30*time.Minute), false)

	clusterID := app.seedCluster(t, ctx, "API shared event", articleA, articleB, articleC)
	app.assignTopic(t, ctx, articleA, topicOne)
	app.assignTopic(t, ctx, articleB, topicTwo)
	app.assignTopic(t, ctx, articleC, topicOne)
	app.assignTopic(t, ctx, articleC, topicTwo)
	app.assignTopic(t, ctx, standalone, topicOne)

	var sidebar model.SidebarData
	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	if sidebar.AllUnread != 2 {
		t.Errorf("AllUnread before = %d, want 2 (one cluster plus one standalone)", sidebar.AllUnread)
	}
	if got := findSidebarTopic(t, sidebar, topicOne).UnreadCount; got != 2 {
		t.Errorf("Topic One UnreadCount before = %d, want 2", got)
	}
	if got := findSidebarTopic(t, sidebar, topicTwo).UnreadCount; got != 1 {
		t.Errorf("Topic Two UnreadCount before = %d, want 1", got)
	}
	for _, feedID := range []int64{feedA, feedB, feedC, feedD} {
		row := findSidebarFeed(t, sidebar, feedID)
		if row.UnreadCount != 1 {
			t.Errorf("feed %d UnreadCount before = %d, want 1", feedID, row.UnreadCount)
		}
		if raw := app.rawFeedUnread(t, ctx, feedID); raw != row.UnreadCount {
			t.Errorf("feed %d sidebar UnreadCount = %d, raw unread = %d", feedID, row.UnreadCount, raw)
		}
	}

	resp := app.requestJSON(t, http.MethodPost, fmt.Sprintf("/api/clusters/%d/read", clusterID),
		map[string]bool{"is_read": true})
	var readResult struct {
		ClusterID          int64   `json:"cluster_id"`
		IsRead             bool    `json:"is_read"`
		AffectedArticleIDs []int64 `json:"affected_article_ids"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &readResult)
	if readResult.ClusterID != clusterID {
		t.Errorf("cluster_id = %d, want %d", readResult.ClusterID, clusterID)
	}
	if !readResult.IsRead {
		t.Error("is_read = false, want true")
	}
	wantAffected := []int64{articleA, articleB, articleC}
	slices.Sort(wantAffected)
	if !slices.Equal(readResult.AffectedArticleIDs, wantAffected) {
		t.Fatalf("affected_article_ids = %v, want %v", readResult.AffectedArticleIDs, wantAffected)
	}

	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	if sidebar.AllUnread != 1 {
		t.Errorf("AllUnread after = %d, want 1 (only the standalone article)", sidebar.AllUnread)
	}
	if got := findSidebarTopic(t, sidebar, topicOne).UnreadCount; got != 1 {
		t.Errorf("Topic One UnreadCount after = %d, want 1", got)
	}
	if got := findSidebarTopic(t, sidebar, topicTwo).UnreadCount; got != 0 {
		t.Errorf("Topic Two UnreadCount after = %d, want 0", got)
	}
	for _, feedID := range []int64{feedA, feedB, feedC} {
		row := findSidebarFeed(t, sidebar, feedID)
		if row.UnreadCount != 0 {
			t.Errorf("cluster feed %d UnreadCount after = %d, want 0", feedID, row.UnreadCount)
		}
		if raw := app.rawFeedUnread(t, ctx, feedID); raw != row.UnreadCount {
			t.Errorf("cluster feed %d sidebar UnreadCount = %d, raw unread = %d", feedID, row.UnreadCount, raw)
		}
	}
	standaloneRow := findSidebarFeed(t, sidebar, feedD)
	if standaloneRow.UnreadCount != 1 {
		t.Errorf("standalone feed UnreadCount after = %d, want 1", standaloneRow.UnreadCount)
	}
	if raw := app.rawFeedUnread(t, ctx, feedD); raw != standaloneRow.UnreadCount {
		t.Errorf("standalone feed sidebar UnreadCount = %d, raw unread = %d", standaloneRow.UnreadCount, raw)
	}

	var topicTwoPage model.StreamPage
	app.getJSON(t, fmt.Sprintf("/api/stream?scope=topic&id=%d", topicTwo), http.StatusOK, &topicTwoPage)
	for _, item := range topicTwoPage.Items {
		if item.Kind == "cluster" && item.ID == clusterID {
			t.Fatalf("topic Two stream still contains the read cluster %d: %+v", clusterID, topicTwoPage.Items)
		}
	}
	if len(topicTwoPage.Items) != 0 {
		t.Errorf("topic Two unread stream items = %d, want 0: %+v", len(topicTwoPage.Items), topicTwoPage.Items)
	}
}

// TestAPIFeedbackSoftDimsInRankedAndChrono proves that a -1 article vote
// dims the article, ranked order moves it last, and chrono order leaves it in
// its published_at position.
func TestAPIFeedbackSoftDimsInRankedAndChrono(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	app := newAPITestApp(t, nil)

	feed := app.seedFeed(t, ctx, "https://api-feedback.example/feed.xml", "Feedback Feed")
	now := time.Now().UTC()
	older := app.seedArticle(t, ctx, feed, "api-feedback-older", now.Add(-2*time.Hour), false)
	newest := app.seedArticle(t, ctx, feed, "api-feedback-newest", now.Add(-time.Hour), false)

	resp := app.requestJSON(t, http.MethodPost, "/api/feedback", map[string]any{
		"target_type": "article",
		"target_id":   newest,
		"value":       -1,
	})
	var feedback struct {
		TargetType string `json:"target_type"`
		TargetID   int64  `json:"target_id"`
		Value      int    `json:"value"`
		IsDimmed   bool   `json:"is_dimmed"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &feedback)
	if feedback.TargetType != "article" || feedback.TargetID != newest {
		t.Errorf("feedback target = %q %d, want article %d", feedback.TargetType, feedback.TargetID, newest)
	}
	if feedback.Value != -1 {
		t.Errorf("feedback value = %d, want -1", feedback.Value)
	}
	if !feedback.IsDimmed {
		t.Error("feedback is_dimmed = false, want true")
	}

	var ranked model.StreamPage
	app.getJSON(t, "/api/stream?scope=all&sort=ranked", http.StatusOK, &ranked)
	requireStreamIDs(t, ranked, []int64{older, newest})
	dimmed := findStreamItem(t, ranked, "article", newest)
	if !dimmed.IsDimmed {
		t.Error("ranked dimmed article IsDimmed = false, want true")
	}
	if dimmed.IsRead {
		t.Error("ranked dimmed article IsRead = true, want false")
	}
	if last := ranked.Items[len(ranked.Items)-1]; last.Kind != "article" || last.ID != newest {
		t.Errorf("ranked last item = %s %d, want dimmed article %d", last.Kind, last.ID, newest)
	}

	var chrono model.StreamPage
	app.getJSON(t, "/api/stream?scope=all&sort=chrono", http.StatusOK, &chrono)
	requireStreamIDs(t, chrono, []int64{newest, older})
	chronoDimmed := findStreamItem(t, chrono, "article", newest)
	if !chronoDimmed.IsDimmed {
		t.Error("chrono dimmed article IsDimmed = false, want true")
	}
	if chronoDimmed.IsRead {
		t.Error("chrono dimmed article IsRead = true, want false")
	}
	if first := chrono.Items[0]; first.Kind != "article" || first.ID != newest {
		t.Errorf("chrono first item = %s %d, want newest article %d in place", first.Kind, first.ID, newest)
	}
}

// TestAPIMarkAllReadAndUndoBulk covers mark-all-read at a timestamp followed
// by the bulk unread undo the UI offers.
func TestAPIMarkAllReadAndUndoBulk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	app := newAPITestApp(t, nil)

	feed := app.seedFeed(t, ctx, "https://api-markall.example/feed.xml", "Mark All Feed")
	before := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	oldest := app.seedArticle(t, ctx, feed, "api-mark-oldest", before.Add(-2*time.Hour), false)
	middle := app.seedArticle(t, ctx, feed, "api-mark-middle", before.Add(-time.Hour), false)
	recent := app.seedArticle(t, ctx, feed, "api-mark-recent", before.Add(-30*time.Minute), false)
	alreadyRead := app.seedArticle(t, ctx, feed, "api-mark-already-read", before.Add(-3*time.Hour), true)
	after := app.seedArticle(t, ctx, feed, "api-mark-after", before.Add(time.Hour), false)
	_ = alreadyRead

	var sidebar model.SidebarData
	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	if sidebar.AllUnread != 4 {
		t.Fatalf("AllUnread before = %d, want 4", sidebar.AllUnread)
	}

	resp := app.requestJSON(t, http.MethodPost, "/api/stream/mark-all-read", map[string]any{
		"scope":            "all",
		"before_timestamp": before.Format(time.RFC3339),
	})
	var marked struct {
		AffectedArticleIDs []int64 `json:"affected_article_ids"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &marked)
	wantMarked := []int64{oldest, middle, recent}
	slices.Sort(wantMarked)
	if !slices.Equal(marked.AffectedArticleIDs, wantMarked) {
		t.Fatalf("affected_article_ids = %v, want only unread articles at/before the timestamp %v",
			marked.AffectedArticleIDs, wantMarked)
	}

	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	if sidebar.AllUnread != 1 {
		t.Errorf("AllUnread after mark-all-read = %d, want 1 (the future article)", sidebar.AllUnread)
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/articles/read-bulk", map[string]any{
		"article_ids": marked.AffectedArticleIDs,
		"is_read":     false,
	})
	var bulk struct {
		Updated int `json:"updated"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &bulk)
	if bulk.Updated != len(wantMarked) {
		t.Errorf("read-bulk updated = %d, want %d", bulk.Updated, len(wantMarked))
	}

	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	if sidebar.AllUnread != 4 {
		t.Errorf("AllUnread after undo = %d, want 4", sidebar.AllUnread)
	}
	if got := app.rawFeedUnread(t, ctx, feed); got != 4 {
		t.Errorf("raw feed unread after undo = %d, want 4", got)
	}
	if state := app.articleReadState(t, ctx, after); state {
		t.Error("article published after before_timestamp was marked read")
	}
}

func (a *apiTestApp) articleReadState(t *testing.T, ctx context.Context, articleID int64) bool {
	t.Helper()
	var isRead bool
	if err := a.db.QueryRow(ctx, `SELECT is_read FROM articles WHERE id = ?`, articleID).Scan(&isRead); err != nil {
		t.Fatalf("load article %d read state: %v", articleID, err)
	}
	return isRead
}

// TestAPIMarkAllReadAllFlagIncludesFutureArticles covers the explicit
// whole-stream mode. Without all, mark-all-read keeps the now/before_timestamp
// cutoff; with all, future-dated unread articles are marked too and
// before_timestamp is ignored.
func TestAPIMarkAllReadAllFlagIncludesFutureArticles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	app := newAPITestApp(t, nil)

	feed := app.seedFeed(t, ctx, "https://api-mark-all-future.example/feed.xml", "Mark All Future Feed")
	otherFeed := app.seedFeed(t, ctx, "https://api-mark-all-other.example/feed.xml", "Other Feed")
	now := time.Now().UTC()
	past := app.seedArticle(t, ctx, feed, "api-mark-all-past", now.Add(-2*time.Hour), false)
	future := app.seedArticle(t, ctx, feed, "api-mark-all-future", now.Add(time.Hour), false)
	otherFuture := app.seedArticle(t, ctx, otherFeed, "api-mark-all-other-future", now.Add(time.Hour), false)

	resp := app.requestJSON(t, http.MethodPost, "/api/stream/mark-all-read", map[string]any{
		"scope": "feed",
		"id":    feed,
	})
	var marked struct {
		AffectedArticleIDs []int64 `json:"affected_article_ids"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &marked)
	if want := []int64{past}; !slices.Equal(marked.AffectedArticleIDs, want) {
		t.Fatalf("mark-all-read without all ids = %v, want only the past article %v",
			marked.AffectedArticleIDs, want)
	}
	if app.articleReadState(t, ctx, future) {
		t.Fatal("mark-all-read without all marked a future-dated article read")
	}

	// all: true ignores before_timestamp, even a malformed one.
	resp = app.requestJSON(t, http.MethodPost, "/api/stream/mark-all-read", map[string]any{
		"scope":            "feed",
		"id":               feed,
		"all":              true,
		"before_timestamp": "not-a-timestamp",
	})
	decodeAPIResponse(t, resp, http.StatusOK, &marked)
	if want := []int64{future}; !slices.Equal(marked.AffectedArticleIDs, want) {
		t.Fatalf("mark-all-read with all ids = %v, want only the future article %v",
			marked.AffectedArticleIDs, want)
	}
	if !app.articleReadState(t, ctx, future) {
		t.Error("mark-all-read with all left the future-dated article unread")
	}
	if app.articleReadState(t, ctx, otherFuture) {
		t.Error("mark-all-read with all marked an article in another feed")
	}
	if got := app.rawFeedUnread(t, ctx, feed); got != 0 {
		t.Errorf("raw feed unread after mark-all-read with all = %d, want 0", got)
	}
}

// TestAPIFeedCRUDAndOPML exercises feed create/duplicate/update/delete plus
// multipart OPML import and the OPML export headers and body.
func TestAPIFeedCRUDAndOPML(t *testing.T) {
	app := newAPITestApp(t, nil)

	var feeds []model.Feed
	app.getJSON(t, "/api/feeds", http.StatusOK, &feeds)
	if len(feeds) != 0 {
		t.Fatalf("initial feeds = %+v, want none", feeds)
	}

	resp := app.requestJSON(t, http.MethodPost, "/api/feeds", map[string]any{
		"url":   "https://api-feeds.example/feed.xml",
		"title": "API Feed",
	})
	var created model.Feed
	decodeAPIResponse(t, resp, http.StatusCreated, &created)
	if created.ID == 0 {
		t.Fatal("created feed ID = 0")
	}
	if created.URL != "https://api-feeds.example/feed.xml" || created.Title != "API Feed" {
		t.Errorf("created feed = %+v, want URL and title from the request", created)
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/feeds", map[string]any{
		"url":   "https://api-feeds.example/feed.xml",
		"title": "Duplicate",
	})
	if msg := decodeAPIError(t, resp, http.StatusConflict); msg != "conflict" {
		t.Errorf("duplicate feed error = %q, want %q", msg, "conflict")
	}

	resp = app.requestJSON(t, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", created.ID), map[string]any{
		"title":         "Renamed API Feed",
		"url":           "https://api-feeds.example/new-feed.xml",
		"category_name": "Engineering",
		"paused":        true,
	})
	var updated model.Feed
	decodeAPIResponse(t, resp, http.StatusOK, &updated)
	if updated.Title != "Renamed API Feed" {
		t.Errorf("updated title = %q, want Renamed API Feed", updated.Title)
	}
	if updated.URL != "https://api-feeds.example/new-feed.xml" {
		t.Errorf("updated url = %q, want https://api-feeds.example/new-feed.xml", updated.URL)
	}
	if updated.CategoryID == nil || updated.CategoryName != "Engineering" {
		t.Errorf("updated category = (%v, %q), want non-nil Engineering", updated.CategoryID, updated.CategoryName)
	}
	if !updated.Paused {
		t.Error("updated paused = false, want true")
	}

	resp = app.requestJSON(t, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", created.ID), map[string]any{
		"url": "javascript:alert(1)",
	})
	if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
		t.Error("invalid feed URL returned empty error")
	}

	resp = app.requestJSON(t, http.MethodPatch, fmt.Sprintf("/api/feeds/%d", created.ID), map[string]any{
		"clear_category": true,
	})
	var clearedCat model.Feed
	decodeAPIResponse(t, resp, http.StatusOK, &clearedCat)
	if clearedCat.CategoryID != nil || clearedCat.CategoryName != "" {
		t.Errorf("after clear_category got (%v, %q), want nil/empty", clearedCat.CategoryID, clearedCat.CategoryName)
	}

	opmlXML := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head><title>Test subscriptions</title></head>
  <body>
    <outline text="Imported Feed" title="Imported Feed" type="rss"
             xmlUrl="https://api-imported.example/feed.xml" htmlUrl="https://api-imported.example/"/>
  </body>
</opml>`
	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	part, err := writer.CreateFormFile("file", "feeds.opml")
	if err != nil {
		t.Fatalf("create multipart file part: %v", err)
	}
	if _, err := io.WriteString(part, opmlXML); err != nil {
		t.Fatalf("write multipart OPML: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	resp = app.request(t, http.MethodPost, "/api/feeds/opml", writer.FormDataContentType(), multipartBody.Bytes())
	var imported struct {
		Imported int `json:"imported"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &imported)
	if imported.Imported < 1 {
		t.Fatalf("imported = %d, want at least 1", imported.Imported)
	}

	app.getJSON(t, "/api/feeds", http.StatusOK, &feeds)
	importedFound := false
	for _, feed := range feeds {
		if feed.URL == "https://api-imported.example/feed.xml" {
			importedFound = true
		}
	}
	if !importedFound {
		t.Fatalf("imported feed missing from /api/feeds: %+v", feeds)
	}

	// A raw OPML body imports too, without multipart framing.
	rawOPML := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head><title>Raw OPML</title></head>
  <body><outline text="Raw Feed" type="rss" xmlUrl="https://api-raw.example/feed.xml"/></body>
</opml>`
	resp = app.request(t, http.MethodPost, "/api/feeds/opml", "text/xml", []byte(rawOPML))
	var rawImported struct {
		Imported int `json:"imported"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &rawImported)
	if rawImported.Imported < 1 {
		t.Errorf("raw OPML imported = %d, want at least 1", rawImported.Imported)
	}

	// Multipart framing without a "file" part is a 400.
	var emptyMultipart bytes.Buffer
	emptyWriter := multipart.NewWriter(&emptyMultipart)
	if err := emptyWriter.Close(); err != nil {
		t.Fatalf("close empty multipart writer: %v", err)
	}
	resp = app.request(t, http.MethodPost, "/api/feeds/opml", emptyWriter.FormDataContentType(), emptyMultipart.Bytes())
	if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
		t.Error("missing multipart file returned an empty error message")
	}

	resp = app.request(t, http.MethodGet, "/api/feeds/opml", "", nil)
	payload := readAPIResponse(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/feeds/opml status = %d, want 200; body = %q", resp.StatusCode, payload)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/xml" {
		t.Errorf("OPML Content-Type = %q, want application/xml", ct)
	}
	disposition := resp.Header.Get("Content-Disposition")
	for _, want := range []string{"attachment", `filename="edition-feeds.opml"`} {
		if !strings.Contains(disposition, want) {
			t.Errorf("OPML Content-Disposition = %q, want it to contain %q", disposition, want)
		}
	}
	if !strings.Contains(string(payload), "https://api-imported.example/feed.xml") {
		t.Errorf("OPML export body does not contain the imported feed URL: %q", payload)
	}
	if !strings.Contains(string(payload), "https://api-raw.example/feed.xml") {
		t.Errorf("OPML export body does not contain the raw-imported feed URL: %q", payload)
	}

	resp = app.request(t, http.MethodDelete, fmt.Sprintf("/api/feeds/%d", created.ID), "", nil)
	if body := readAPIResponse(t, resp); resp.StatusCode != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("DELETE feed status = %d, body = %q; want 204 with no body", resp.StatusCode, body)
	}

	app.getJSON(t, "/api/feeds", http.StatusOK, &feeds)
	for _, feed := range feeds {
		if feed.ID == created.ID {
			t.Fatalf("deleted feed %d still listed: %+v", created.ID, feeds)
		}
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/feeds/discover", map[string]any{
		"url": "https://discover.example",
	})
	var discovered []model.DiscoveredFeed
	decodeAPIResponse(t, resp, http.StatusOK, &discovered)
	if len(discovered) != 1 || discovered[0].URL != "https://discover.example/feed.xml" {
		t.Errorf("discovered feeds = %+v, want the recorded discoverer result", discovered)
	}
	if calls := app.discoverer.callCount(); calls != 1 {
		t.Errorf("discoverer calls = %d, want 1", calls)
	}
}

func TestAPIDiscoverFeedsLogsSafeFailure(t *testing.T) {
	const requestBody = `{"url":"https://submitted-user:submitted-pass@example.invalid/submitted-path?q=submitted-query#submitted-fragment"}`
	const redirectURL = "https://redirect.invalid/redirect-path?q=redirect-query"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", &url.Error{Op: "Get", URL: redirectURL, Err: context.DeadlineExceeded}, "feed discovery: request timed out"},
		{"canceled", &url.Error{Op: "Get", URL: redirectURL, Err: context.Canceled}, "feed discovery: request canceled"},
		{"transport", &url.Error{Op: "Get", URL: redirectURL, Err: errors.New("private detail")}, "feed discovery: request failed"},
		{"other", errors.New("private detail"), "feed discovery failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			prevWriter, prevFlags := log.Writer(), log.Flags()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() {
				slog.SetDefault(prev)
				log.SetOutput(prevWriter)
				log.SetFlags(prevFlags)
			})

			router := api.NewRouter(api.RouterDeps{
				Feeds: service.NewFeedService(nil, &recordingDiscoverer{err: tc.err}, nil, nil),
			})
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/feeds/discover", strings.NewReader(requestBody)))
			if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != `{"error":"internal server error"}` {
				t.Fatalf("unexpected discovery response (status %d)", w.Code)
			}
			for _, marker := range []string{"submitted-", "example.invalid", "redirect.invalid", "redirect-", "private detail"} {
				if strings.Contains(logs.String(), marker) {
					t.Errorf("server log contains private discovery detail %q", marker)
				}
			}
			var record struct {
				Msg   string
				Error string
			}
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("decode log record: %v", err)
			}
			if record.Msg != "api internal error" || record.Error != tc.want {
				t.Errorf("expected a log event with category %q", tc.want)
			}
		})
	}
}

// TestAPIDeleteFeedSoftUnsubscribesPreservingArticles proves DELETE
// /api/feeds/{id} keeps historical articles while hiding the feed from the
// feed list and sidebar.
func TestAPIDeleteFeedSoftUnsubscribesPreservingArticles(t *testing.T) {
	app := newAPITestApp(t, nil)
	ctx := context.Background()

	resp := app.requestJSON(t, http.MethodPost, "/api/feeds", map[string]any{
		"url":   "https://soft-delete.example/feed.xml",
		"title": "Soft Deleted Feed",
	})
	var created model.Feed
	decodeAPIResponse(t, resp, http.StatusCreated, &created)

	for _, article := range []struct {
		guid  string
		saved bool
		title string
		read  bool
	}{
		{guid: "soft-unread", title: "Unread Archive", saved: false},
		{guid: "soft-saved", title: "Saved Archive", saved: true},
	} {
		if _, err := app.db.Exec(ctx, `
			INSERT INTO articles (feed_id, guid, url, title, published_at, is_read, is_saved)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			created.ID, article.guid, "https://soft-delete.example/"+article.guid,
			article.title, db.Now(), article.read, article.saved); err != nil {
			t.Fatalf("insert article %q: %v", article.guid, err)
		}
	}

	var before model.SidebarData
	app.getJSON(t, "/api/sidebar", http.StatusOK, &before)
	if before.AllUnread != 2 {
		t.Fatalf("AllUnread before delete = %d, want 2", before.AllUnread)
	}
	feedFound := false
	for _, feed := range before.Feeds {
		if feed.ID == created.ID {
			feedFound = true
		}
	}
	if !feedFound {
		t.Fatalf("feed %d missing from sidebar before delete: %+v", created.ID, before.Feeds)
	}

	resp = app.request(t, http.MethodDelete, fmt.Sprintf("/api/feeds/%d", created.ID), "", nil)
	if body := readAPIResponse(t, resp); resp.StatusCode != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("DELETE feed status = %d, body = %q; want 204 with no body", resp.StatusCode, body)
	}

	var articleCount, savedUnreadCount int
	if err := app.db.QueryRow(ctx,
		`SELECT count(*) FROM articles WHERE feed_id = ?`, created.ID).Scan(&articleCount); err != nil {
		t.Fatalf("count articles after delete: %v", err)
	}
	if articleCount != 2 {
		t.Errorf("articles after delete = %d, want 2 preserved", articleCount)
	}
	if err := app.db.QueryRow(ctx,
		`SELECT count(*) FROM articles WHERE feed_id = ? AND is_saved = 1 AND is_read = 0`,
		created.ID).Scan(&savedUnreadCount); err != nil {
		t.Fatalf("count unread saved articles after delete: %v", err)
	}
	if savedUnreadCount != 1 {
		t.Errorf("unread saved articles after delete = %d, want 1", savedUnreadCount)
	}

	var feeds []model.Feed
	app.getJSON(t, "/api/feeds", http.StatusOK, &feeds)
	for _, feed := range feeds {
		if feed.ID == created.ID {
			t.Errorf("unsubscribed feed %d still listed by /api/feeds: %+v", created.ID, feeds)
		}
	}

	var after model.SidebarData
	app.getJSON(t, "/api/sidebar", http.StatusOK, &after)
	for _, feed := range after.Feeds {
		if feed.ID == created.ID {
			t.Errorf("unsubscribed feed %d still in /api/sidebar: %+v", created.ID, after.Feeds)
		}
	}
	if after.AllUnread != 1 {
		t.Errorf("AllUnread after delete = %d, want 1 (saved unread preserved)", after.AllUnread)
	}

	var page model.StreamPage
	app.getJSON(t, fmt.Sprintf("/api/stream?scope=feed&id=%d&filter=all&sort=chrono", created.ID),
		http.StatusOK, &page)
	if len(page.Items) != 2 {
		t.Fatalf("historical stream items = %d, want 2", len(page.Items))
	}
	for _, item := range page.Items {
		if item.FeedTitle != "Soft Deleted Feed" {
			t.Errorf("historical item %d FeedTitle = %q, want Soft Deleted Feed", item.ID, item.FeedTitle)
		}
	}
}

// TestAPIAuthGatingAndHealthBypass proves only protected routes demand a
// session and that login/logout drive the session cookie end to end.
func TestAPIAuthGatingAndHealthBypass(t *testing.T) {
	auth, err := api.NewAuthManager("hunter2", "", "test-secret")
	if err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	app := newAPITestApp(t, auth)

	resp := app.request(t, http.MethodGet, "/api/sidebar", "", nil)
	if msg := decodeAPIError(t, resp, http.StatusUnauthorized); msg != "unauthorized" {
		t.Errorf("unauthenticated sidebar error = %q, want %q", msg, "unauthorized")
	}

	var health model.HealthStatus
	app.getJSON(t, "/api/health", http.StatusOK, &health)
	if !health.DBOK {
		t.Error("health db_ok = false, want true")
	}

	var status struct {
		AuthEnabled   bool `json:"auth_enabled"`
		Authenticated bool `json:"authenticated"`
	}
	app.getJSON(t, "/api/auth/status", http.StatusOK, &status)
	if !status.AuthEnabled {
		t.Error("auth_enabled = false, want true")
	}
	if status.Authenticated {
		t.Error("authenticated = true before login, want false")
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/auth/login", map[string]string{"password": "hunter2"})
	decodeAPIResponse(t, resp, http.StatusOK, nil)
	var session *http.Cookie
	for _, cookie := range resp.Cookies() {
		if cookie.Name == api.SessionCookieName {
			session = cookie
		}
	}
	if session == nil {
		t.Fatalf("login did not set the %q cookie: %v", api.SessionCookieName, resp.Header.Values("Set-Cookie"))
	}
	if !session.HttpOnly {
		t.Error("session cookie HttpOnly = false, want true")
	}
	if session.SameSite != http.SameSiteLaxMode {
		t.Errorf("session cookie SameSite = %v, want Lax", session.SameSite)
	}

	// The shared cookie jar carries the session into the next request.
	app.getJSON(t, "/api/sidebar", http.StatusOK, nil)

	resp = app.requestJSON(t, http.MethodPost, "/api/auth/logout", nil)
	decodeAPIResponse(t, resp, http.StatusOK, nil)

	resp = app.request(t, http.MethodGet, "/api/sidebar", "", nil)
	if msg := decodeAPIError(t, resp, http.StatusUnauthorized); msg != "unauthorized" {
		t.Errorf("sidebar after logout error = %q, want %q", msg, "unauthorized")
	}
}

// TestAPIUnknownAPIPathAndSPAFallback proves unknown API paths stay JSON 404s
// while extensionless client routes fall back to the SPA index.
func TestAPIUnknownAPIPathAndSPAFallback(t *testing.T) {
	app := newAPITestApp(t, nil)

	resp := app.request(t, http.MethodGet, "/api/nope", "", nil)
	if msg := decodeAPIError(t, resp, http.StatusNotFound); msg != "not found" {
		t.Errorf("unknown API path error = %q, want %q", msg, "not found")
	}

	for _, path := range []string{"/", "/reader/topic/3"} {
		resp := app.request(t, http.MethodGet, path, "", nil)
		payload := readAPIResponse(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200; body = %q", path, resp.StatusCode, payload)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q, want text/html", path, ct)
		}
		if !strings.Contains(string(payload), apiTestIndexMarker) {
			t.Errorf("GET %s body does not contain the SPA index marker: %q", path, payload)
		}
	}
}

// TestAPIArticleStateAndRequestValidation covers the article detail/read/save
// routes and the validation and error-mapping branches the required tests do
// not otherwise reach.
func TestAPIArticleStateAndRequestValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	app := newAPITestApp(t, nil)

	feed := app.seedFeed(t, ctx, "https://api-article-state.example/feed.xml", "Article State Feed")
	article := app.seedArticle(t, ctx, feed, "api-article-state", time.Now().UTC().Add(-time.Hour), false)

	var got model.Article
	app.getJSON(t, fmt.Sprintf("/api/articles/%d", article), http.StatusOK, &got)
	if got.ID != article || got.FeedTitle != "Article State Feed" || got.IsRead {
		t.Errorf("article = {id %d feed_title %q is_read %v}, want {id %d feed_title %q is_read false}",
			got.ID, got.FeedTitle, got.IsRead, article, "Article State Feed")
	}

	resp := app.request(t, http.MethodGet, fmt.Sprintf("/api/articles/%d", int64(1)<<62), "", nil)
	if msg := decodeAPIError(t, resp, http.StatusNotFound); msg != "not found" {
		t.Errorf("missing article error = %q, want %q", msg, "not found")
	}
	resp = app.request(t, http.MethodGet, "/api/articles/not-a-number", "", nil)
	if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
		t.Error("non-numeric article id returned an empty error message")
	}

	resp = app.requestJSON(t, http.MethodPost, fmt.Sprintf("/api/articles/%d/read", article),
		map[string]bool{"is_read": true})
	var readResult struct {
		ArticleID int64 `json:"article_id"`
		IsRead    bool  `json:"is_read"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &readResult)
	if readResult.ArticleID != article || !readResult.IsRead {
		t.Errorf("read result = %+v, want article %d read", readResult, article)
	}
	app.getJSON(t, fmt.Sprintf("/api/articles/%d", article), http.StatusOK, &got)
	if !got.IsRead || got.ReadAt == nil {
		t.Errorf("article after read = {is_read %v read_at %v}, want read with a timestamp", got.IsRead, got.ReadAt)
	}

	resp = app.requestJSON(t, http.MethodPost, fmt.Sprintf("/api/articles/%d/save", article),
		map[string]bool{"is_saved": true})
	var saveResult struct {
		ArticleID int64 `json:"article_id"`
		IsSaved   bool  `json:"is_saved"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &saveResult)
	if saveResult.ArticleID != article || !saveResult.IsSaved {
		t.Errorf("save result = %+v, want article %d saved", saveResult, article)
	}
	app.getJSON(t, fmt.Sprintf("/api/articles/%d", article), http.StatusOK, &got)
	if !got.IsSaved || got.SavedAt == nil {
		t.Errorf("article after save = {is_saved %v saved_at %v}, want saved with a timestamp", got.IsSaved, got.SavedAt)
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/articles/read-bulk",
		map[string]any{"article_ids": []int64{}, "is_read": true})
	var bulk struct {
		Updated int `json:"updated"`
	}
	decodeAPIResponse(t, resp, http.StatusOK, &bulk)
	if bulk.Updated != 0 {
		t.Errorf("empty read-bulk updated = %d, want 0", bulk.Updated)
	}

	badBodies := []struct {
		name string
		path string
		body string
	}{
		{name: "read missing is_read", path: fmt.Sprintf("/api/articles/%d/read", article), body: `{}`},
		{name: "save missing is_saved", path: fmt.Sprintf("/api/articles/%d/save", article), body: `{}`},
		{name: "bulk missing is_read", path: "/api/articles/read-bulk", body: `{}`},
		{name: "cluster read missing is_read", path: "/api/clusters/999/read", body: `{}`},
		{
			name: "mark-all-read bad timestamp",
			path: "/api/stream/mark-all-read",
			body: `{"scope":"all","before_timestamp":"not-a-timestamp"}`,
		},
		{name: "trailing JSON garbage", path: fmt.Sprintf("/api/articles/%d/read", article), body: `{"is_read":true}{}`},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			resp := app.request(t, http.MethodPost, tc.path, "application/json", []byte(tc.body))
			if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
				t.Error("validation error returned an empty message")
			}
		})
	}

	badStreamQueries := []struct {
		name string
		path string
	}{
		{name: "missing scope", path: "/api/stream"},
		{name: "invalid scope", path: "/api/stream?scope=bogus"},
		{name: "invalid limit", path: "/api/stream?scope=all&limit=abc"},
		{name: "invalid id", path: "/api/stream?scope=topic&id=abc"},
	}
	for _, tc := range badStreamQueries {
		t.Run(tc.name, func(t *testing.T) {
			resp := app.request(t, http.MethodGet, tc.path, "", nil)
			if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
				t.Error("stream validation error returned an empty message")
			}
		})
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/feedback",
		map[string]any{"target_type": "feed", "target_id": article, "value": 1})
	if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg != "invalid input" {
		t.Errorf("invalid feedback target error = %q, want %q", msg, "invalid input")
	}
	resp = app.requestJSON(t, http.MethodPost, "/api/feedback",
		map[string]any{"target_type": "article", "target_id": int64(1) << 62, "value": -1})
	if msg := decodeAPIError(t, resp, http.StatusNotFound); msg != "not found" {
		t.Errorf("missing feedback target error = %q, want %q", msg, "not found")
	}

	resp = app.request(t, http.MethodGet, "/api", "", nil)
	if msg := decodeAPIError(t, resp, http.StatusNotFound); msg != "not found" {
		t.Errorf("bare /api error = %q, want %q", msg, "not found")
	}
}

func TestAPICustomTopicsCRUDAndSidebar(t *testing.T) {
	app := newAPITestApp(t, nil)

	resp := app.requestJSON(t, http.MethodPost, "/api/topics", map[string]any{
		"name":   "Outage Postmortems",
		"prompt": "Detailed engineering postmortems of production outages and root-cause analyses.",
	})
	var created model.Topic
	decodeAPIResponse(t, resp, http.StatusCreated, &created)
	if created.ID == 0 || created.Source != "manual" || created.Prompt == "" {
		t.Fatalf("created topic = %+v, want manual custom topic with prompt", created)
	}

	var sidebar model.SidebarData
	app.getJSON(t, "/api/sidebar", http.StatusOK, &sidebar)
	found := false
	for _, topic := range sidebar.Topics {
		if topic.ID == created.ID && topic.Source == "manual" && topic.Prompt == created.Prompt {
			found = true
		}
	}
	if !found {
		t.Fatalf("sidebar topics missing custom topic with source/prompt: %+v", sidebar.Topics)
	}

	resp = app.requestJSON(t, http.MethodPatch, fmt.Sprintf("/api/topics/%d", created.ID), map[string]any{
		"name":   "Production Postmortems",
		"prompt": "Incident postmortems, SRE outage writeups, and cascading failure analyses.",
	})
	var updated model.Topic
	decodeAPIResponse(t, resp, http.StatusOK, &updated)
	if updated.Name != "Production Postmortems" || !strings.Contains(updated.Prompt, "SRE outage") {
		t.Fatalf("updated topic = %+v", updated)
	}

	var listed []model.Topic
	app.getJSON(t, "/api/topics", http.StatusOK, &listed)
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("listed topics = %+v, want 1 matching topic", listed)
	}

	resp = app.requestJSON(t, http.MethodPost, "/api/topics", map[string]any{
		"name":   "Missing Prompt",
		"prompt": "   ",
	})
	if msg := decodeAPIError(t, resp, http.StatusBadRequest); msg == "" {
		t.Fatal("blank prompt expected 400 error")
	}

	resp = app.request(t, http.MethodDelete, fmt.Sprintf("/api/topics/%d", created.ID), "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/topics/%d status = %d, want 204", created.ID, resp.StatusCode)
	}
	_ = resp.Body.Close()

	app.getJSON(t, "/api/topics", http.StatusOK, &listed)
	if len(listed) != 0 {
		t.Fatalf("topics after delete = %+v, want none", listed)
	}
}
