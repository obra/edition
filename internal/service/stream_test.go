package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/service"
)

func insertID(t *testing.T, pool db.DB, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		t.Fatalf("insert seed row: %v\nSQL: %s", err, sql)
	}
	return id
}

func execSeed(t *testing.T, pool db.DB, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec seed statement: %v\nSQL: %s", err, sql)
	}
}

func seedFeed(t *testing.T, pool db.DB, title string) int64 {
	t.Helper()
	slug := strings.ToLower(strings.ReplaceAll(title, " ", "-"))
	return insertID(t, pool,
		`INSERT INTO feeds (url, title) VALUES ($1, $2) RETURNING id`,
		"https://example.com/"+slug+".xml", title)
}

func seedTopic(t *testing.T, pool db.DB, slug, name string) int64 {
	t.Helper()
	return insertID(t, pool,
		`INSERT INTO topics (slug, name, description) VALUES ($1, $2, $3) RETURNING id`,
		slug, name, name+" description")
}

type articleSpec struct {
	Title         string
	Author        string
	ContentHTML   string
	ContentText   string
	ExtractedHTML string
	ExtractedText string
	PublishedAt   time.Time
	IsRead        bool
	IsSaved       bool
	SavedAt       *time.Time
}

func seedArticle(t *testing.T, pool db.DB, feedID int64, spec articleSpec) int64 {
	t.Helper()
	slug := strings.ToLower(strings.ReplaceAll(spec.Title, " ", "-"))
	return insertID(t, pool, `
		INSERT INTO articles (feed_id, guid, url, title, author, content_html, content_text, extracted_html, extracted_text, published_at, is_read, is_saved, saved_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id`,
		feedID, spec.Title, "https://example.com/articles/"+slug,
		spec.Title, spec.Author, spec.ContentHTML, spec.ContentText,
		spec.ExtractedHTML, spec.ExtractedText,
		spec.PublishedAt, spec.IsRead, spec.IsSaved, spec.SavedAt)
}

func addArticleTopic(t *testing.T, pool db.DB, articleID, topicID int64, confidence float32) {
	t.Helper()
	execSeed(t, pool,
		`INSERT INTO article_topics (article_id, topic_id, confidence) VALUES ($1, $2, $3)`,
		articleID, topicID, confidence)
}

func setArticleScore(t *testing.T, pool db.DB, articleID int64, affinity float32, dimmed bool) {
	t.Helper()
	execSeed(t, pool,
		`INSERT INTO article_scores (article_id, affinity_score, is_dimmed) VALUES ($1, $2, $3)`,
		articleID, affinity, dimmed)
}

func addFeedback(t *testing.T, pool db.DB, targetType string, targetID int64, value int16) {
	t.Helper()
	execSeed(t, pool,
		`INSERT INTO feedback (target_type, target_id, value) VALUES ($1, $2, $3)`,
		targetType, targetID, value)
}

func seedCluster(t *testing.T, pool db.DB, headline string, lastPublished time.Time, articleIDs ...int64) int64 {
	t.Helper()
	clusterID := insertID(t, pool, `
		INSERT INTO story_clusters (headline, overview_html, first_published_at, last_published_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id`,
		headline, "<p>"+headline+"</p>", lastPublished.Add(-time.Hour), lastPublished)
	for _, articleID := range articleIDs {
		execSeed(t, pool,
			`INSERT INTO story_cluster_articles (cluster_id, article_id) VALUES ($1, $2)`,
			clusterID, articleID)
	}
	return clusterID
}

func sidebarTopic(t *testing.T, sidebar *model.SidebarData, id int64) model.SidebarTopic {
	t.Helper()
	for _, topic := range sidebar.Topics {
		if topic.ID == id {
			return topic
		}
	}
	t.Fatalf("sidebar topic %d not found in %+v", id, sidebar.Topics)
	return model.SidebarTopic{}
}

func sidebarFeed(t *testing.T, sidebar *model.SidebarData, id int64) model.SidebarFeed {
	t.Helper()
	for _, feed := range sidebar.Feeds {
		if feed.ID == id {
			return feed
		}
	}
	t.Fatalf("sidebar feed %d not found in %+v", id, sidebar.Feeds)
	return model.SidebarFeed{}
}

func streamItem(t *testing.T, page *model.StreamPage, kind string, id int64) model.StreamItem {
	t.Helper()
	for _, item := range page.Items {
		if item.Kind == kind && item.ID == id {
			return item
		}
	}
	t.Fatalf("%s item %d not found; page has %d items: %+v", kind, id, len(page.Items), page.Items)
	return model.StreamItem{}
}

func pageItemIDs(page *model.StreamPage) []int64 {
	ids := make([]int64, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func requireItemIDs(t *testing.T, page *model.StreamPage, want []int64) {
	t.Helper()
	if got := pageItemIDs(page); !slices.Equal(got, want) {
		t.Fatalf("stream item IDs = %v, want %v", got, want)
	}
}

// TestStreamMultiTopicClusterAndSharedUnreadCounts proves that a story
// cluster is one triage unit for AllUnread while each topic that shares a
// member article still counts it, and that cluster unread state only clears
// when every member is read.
func TestStreamMultiTopicClusterAndSharedUnreadCounts(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feedA := seedFeed(t, pool, "Alpha Feed")
	feedB := seedFeed(t, pool, "Beta Feed")
	feedC := seedFeed(t, pool, "Gamma Feed")
	feedD := seedFeed(t, pool, "Delta Feed")

	topic1 := seedTopic(t, pool, "topic-one", "Topic One")
	topic2 := seedTopic(t, pool, "topic-two", "Topic Two")

	articleA := seedArticle(t, pool, feedA, articleSpec{
		Title:       "Cluster article A",
		ContentText: "Deep coverage of the shared event.",
		PublishedAt: now.Add(-3 * time.Hour),
	})
	articleB := seedArticle(t, pool, feedB, articleSpec{
		Title:       "Cluster article B",
		ContentText: "A second outlet reports on the shared event.",
		PublishedAt: now.Add(-2 * time.Hour),
	})
	articleC := seedArticle(t, pool, feedC, articleSpec{
		Title:       "Cluster article C",
		ContentText: "A third outlet covers the shared event too.",
		PublishedAt: now.Add(-time.Hour),
	})
	standalone := seedArticle(t, pool, feedD, articleSpec{
		Title:       "Standalone topic article",
		ContentText: "Only one feed carried this item.",
		PublishedAt: now.Add(-30 * time.Minute),
	})

	clusterID := seedCluster(t, pool, "Shared event", now.Add(-time.Hour), articleA, articleB, articleC)

	addArticleTopic(t, pool, articleA, topic1, 0.9)
	addArticleTopic(t, pool, articleB, topic2, 0.8)
	addArticleTopic(t, pool, articleC, topic1, 0.7)
	addArticleTopic(t, pool, articleC, topic2, 0.6)
	addArticleTopic(t, pool, standalone, topic1, 0.95)

	sidebar, err := svc.GetSidebar(ctx)
	if err != nil {
		t.Fatalf("GetSidebar: %v", err)
	}
	if sidebar.AllUnread != 2 {
		t.Errorf("AllUnread = %d, want 2 (one cluster plus one unclustered article)", sidebar.AllUnread)
	}
	if sidebar.SavedCount != 0 {
		t.Errorf("SavedCount = %d, want 0", sidebar.SavedCount)
	}
	topicOne := sidebarTopic(t, sidebar, topic1)
	if topicOne.UnreadCount != 2 {
		t.Errorf("Topic One UnreadCount = %d, want 2 (cluster plus unclustered article)", topicOne.UnreadCount)
	}
	if topicOne.SortScore != 2 {
		t.Errorf("Topic One SortScore = %v, want 2", topicOne.SortScore)
	}
	topicTwo := sidebarTopic(t, sidebar, topic2)
	if topicTwo.UnreadCount != 1 {
		t.Errorf("Topic Two UnreadCount = %d, want 1 (shared cluster counted once)", topicTwo.UnreadCount)
	}
	if topicTwo.SortScore != 1 {
		t.Errorf("Topic Two SortScore = %v, want 1", topicTwo.SortScore)
	}

	rows, err := pool.Query(ctx,
		`SELECT feed_id, count(*) FROM articles WHERE NOT is_read GROUP BY feed_id`)
	if err != nil {
		t.Fatalf("query raw feed unread counts: %v", err)
	}
	rawUnread := map[int64]int{}
	for rows.Next() {
		var feedID int64
		var count int
		if err := rows.Scan(&feedID, &count); err != nil {
			t.Fatalf("scan raw feed unread count: %v", err)
		}
		rawUnread[feedID] = count
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate raw feed unread counts: %v", err)
	}
	rows.Close()
	if len(sidebar.Feeds) != 4 {
		t.Fatalf("sidebar feeds = %d, want 4", len(sidebar.Feeds))
	}
	for _, feed := range sidebar.Feeds {
		if feed.UnreadCount != rawUnread[feed.ID] {
			t.Errorf("feed %q UnreadCount = %d, raw unread articles = %d", feed.Title, feed.UnreadCount, rawUnread[feed.ID])
		}
		if feed.UnreadCount != 1 {
			t.Errorf("feed %q UnreadCount = %d, want 1", feed.Title, feed.UnreadCount)
		}
	}

	page, err := svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream all/unread: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("all/unread stream items = %d, want 2 (cluster plus standalone)", len(page.Items))
	}
	clusterItem := streamItem(t, page, "cluster", clusterID)
	if clusterItem.IsRead {
		t.Error("cluster IsRead = true with unread members")
	}
	if clusterItem.ArticleCount != 3 {
		t.Errorf("cluster ArticleCount = %d, want 3", clusterItem.ArticleCount)
	}
	if clusterItem.DistinctFeedCount != 3 {
		t.Errorf("cluster DistinctFeedCount = %d, want 3", clusterItem.DistinctFeedCount)
	}

	// Marking a single member read must leave the cluster unread and must not
	// change the cluster's contribution to either topic.
	execSeed(t, pool, `UPDATE articles SET is_read = true WHERE id = $1`, articleC)

	sidebar, err = svc.GetSidebar(ctx)
	if err != nil {
		t.Fatalf("GetSidebar after one read: %v", err)
	}
	topicOne = sidebarTopic(t, sidebar, topic1)
	topicTwo = sidebarTopic(t, sidebar, topic2)
	if topicOne.UnreadCount != 2 {
		t.Errorf("Topic One UnreadCount after one member read = %d, want 2", topicOne.UnreadCount)
	}
	if topicTwo.UnreadCount != 1 {
		t.Errorf("Topic Two UnreadCount after one member read = %d, want 1", topicTwo.UnreadCount)
	}

	page, err = svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream all/unread after one read: %v", err)
	}
	clusterItem = streamItem(t, page, "cluster", clusterID)
	if clusterItem.IsRead {
		t.Error("cluster IsRead = true with one read and two unread members")
	}

	// With every member read, the cluster stops contributing entirely.
	execSeed(t, pool, `UPDATE articles SET is_read = true WHERE `+pool.Dialect().InArray("id", "$1"),
		[]int64{articleA, articleB, articleC})

	sidebar, err = svc.GetSidebar(ctx)
	if err != nil {
		t.Fatalf("GetSidebar after all read: %v", err)
	}
	if sidebar.AllUnread != 1 {
		t.Errorf("AllUnread after all cluster members read = %d, want 1", sidebar.AllUnread)
	}
	topicOne = sidebarTopic(t, sidebar, topic1)
	topicTwo = sidebarTopic(t, sidebar, topic2)
	if topicOne.UnreadCount != 1 {
		t.Errorf("Topic One UnreadCount after all cluster members read = %d, want 1", topicOne.UnreadCount)
	}
	if topicTwo.UnreadCount != 0 {
		t.Errorf("Topic Two UnreadCount after all cluster members read = %d, want 0", topicTwo.UnreadCount)
	}

	page, err = svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream all/unread after all read: %v", err)
	}
	requireItemIDs(t, page, []int64{standalone})
	if page.Items[0].Kind != "article" {
		t.Errorf("remaining item kind = %q, want article", page.Items[0].Kind)
	}

	topicTwoPage, err := svc.GetStream(ctx, model.StreamQuery{Scope: "topic", ScopeID: topic2, Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream topic two/unread after all read: %v", err)
	}
	if len(topicTwoPage.Items) != 0 {
		t.Errorf("topic two unread stream items = %d, want 0: %+v", len(topicTwoPage.Items), topicTwoPage.Items)
	}
	topicOnePage, err := svc.GetStream(ctx, model.StreamQuery{Scope: "topic", ScopeID: topic1, Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream topic one/unread after all read: %v", err)
	}
	requireItemIDs(t, topicOnePage, []int64{standalone})
}

// TestStreamRankedVsChronoAndDimmedOrdering proves ranked mode keeps every
// non-dimmed item above every dimmed one even when the dimmed item has the
// higher raw rank score, while chrono mode is a strict published_at ordering
// that leaves dimmed items in place.
func TestStreamRankedVsChronoAndDimmedOrdering(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feed := seedFeed(t, pool, "Ordering Feed")

	plainRecent := seedArticle(t, pool, feed, articleSpec{
		Title:       "Plain recent",
		ContentText: "No affinity boost.",
		PublishedAt: now.Add(-2 * time.Hour),
	})
	setArticleScore(t, pool, plainRecent, 0, false)

	affinityOlder := seedArticle(t, pool, feed, articleSpec{
		Title:       "Affinity older",
		ContentText: "High affinity but older.",
		PublishedAt: now.Add(-10 * time.Hour),
	})
	setArticleScore(t, pool, affinityOlder, 0.5, false)

	dimmedTop := seedArticle(t, pool, feed, articleSpec{
		Title:       "Dimmed top",
		ContentText: "Highest raw score but dimmed.",
		PublishedAt: now,
	})
	setArticleScore(t, pool, dimmedTop, 0.9, true)

	dimmedOld := seedArticle(t, pool, feed, articleSpec{
		Title:       "Dimmed old",
		ContentText: "Dimmed and old.",
		PublishedAt: now.Add(-30 * time.Hour),
	})
	setArticleScore(t, pool, dimmedOld, 0.1, true)

	ranked, err := svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "all", Sort: "ranked"})
	if err != nil {
		t.Fatalf("GetStream ranked: %v", err)
	}
	requireItemIDs(t, ranked, []int64{affinityOlder, plainRecent, dimmedTop, dimmedOld})
	wantDimmed := map[int64]bool{
		affinityOlder: false,
		plainRecent:   false,
		dimmedTop:     true,
		dimmedOld:     true,
	}
	for i, item := range ranked.Items {
		if item.IsDimmed != wantDimmed[item.ID] {
			t.Errorf("ranked item %d IsDimmed = %v, want %v", item.ID, item.IsDimmed, wantDimmed[item.ID])
		}
		if i < 2 && item.IsDimmed {
			t.Errorf("ranked item %d at position %d is dimmed among non-dimmed items", item.ID, i)
		}
		if i >= 2 && !item.IsDimmed {
			t.Errorf("ranked item %d at position %d is not dimmed among dimmed items", item.ID, i)
		}
	}

	dimmedItem := streamItem(t, ranked, "article", dimmedTop)
	plainItem := streamItem(t, ranked, "article", plainRecent)
	if dimmedItem.RankScore <= plainItem.RankScore {
		t.Fatalf("dimmed top RankScore = %f, plain recent RankScore = %f; want dimmed raw score higher",
			dimmedItem.RankScore, plainItem.RankScore)
	}
	olderItem := streamItem(t, ranked, "article", affinityOlder)
	if olderItem.RankScore <= plainItem.RankScore {
		t.Errorf("affinity older RankScore = %f, plain recent RankScore = %f; want affinity older higher",
			olderItem.RankScore, plainItem.RankScore)
	}
	oldDimmedItem := streamItem(t, ranked, "article", dimmedOld)
	if dimmedItem.RankScore <= oldDimmedItem.RankScore {
		t.Errorf("dimmed top RankScore = %f, dimmed old RankScore = %f; want dimmed top higher",
			dimmedItem.RankScore, oldDimmedItem.RankScore)
	}

	chrono, err := svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "all", Sort: "chrono"})
	if err != nil {
		t.Fatalf("GetStream chrono: %v", err)
	}
	requireItemIDs(t, chrono, []int64{dimmedTop, plainRecent, affinityOlder, dimmedOld})
	for _, item := range chrono.Items {
		if item.IsDimmed != wantDimmed[item.ID] {
			t.Errorf("chrono item %d IsDimmed = %v, want %v", item.ID, item.IsDimmed, wantDimmed[item.ID])
		}
	}
}

// TestStreamFullTextSearchAndSavedScope proves full-text search matches both
// content_text and extracted_text, and that the saved scope is a flat saved
// article list ordered by saved_at when sorted chrono.
func TestStreamFullTextSearchAndSavedScope(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feed := seedFeed(t, pool, "Search Feed")

	contentMatch := seedArticle(t, pool, feed, articleSpec{
		Title:       "Nixie story",
		ContentText: "A restored nixie tube display glows on the shelf.",
		PublishedAt: now.Add(-time.Hour),
	})
	extractedMatch := seedArticle(t, pool, feed, articleSpec{
		Title:         "Clock build",
		ExtractedText: "The nixie driver board arrived today.",
		PublishedAt:   now.Add(-2 * time.Hour),
	})
	nonMatch := seedArticle(t, pool, feed, articleSpec{
		Title:       "Garden notes",
		ContentText: "Tomatoes and basil are thriving.",
		PublishedAt: now.Add(-3 * time.Hour),
	})

	page, err := svc.GetStream(ctx, model.StreamQuery{
		Scope:  "all",
		Filter: "all",
		Query:  "nixie",
	})
	if err != nil {
		t.Fatalf("GetStream search: %v", err)
	}
	requireItemIDs(t, page, []int64{contentMatch, extractedMatch})
	if slices.Contains(pageItemIDs(page), nonMatch) {
		t.Errorf("search page contains non-matching article %d", nonMatch)
	}

	savedNewAt := now.Add(-time.Hour)
	savedMidAt := now.Add(-2 * time.Hour)
	savedOldAt := now.Add(-3 * time.Hour)
	savedNew := seedArticle(t, pool, feed, articleSpec{
		Title:       "Saved newest",
		ContentText: "Saved most recently.",
		PublishedAt: now.Add(-30 * time.Hour),
		IsSaved:     true,
		SavedAt:     &savedNewAt,
	})
	savedMid := seedArticle(t, pool, feed, articleSpec{
		Title:       "Saved middle",
		ContentText: "Saved in the middle and already read.",
		PublishedAt: now.Add(-20 * time.Hour),
		IsRead:      true,
		IsSaved:     true,
		SavedAt:     &savedMidAt,
	})
	savedOld := seedArticle(t, pool, feed, articleSpec{
		Title:       "Saved oldest",
		ContentText: "Saved first.",
		PublishedAt: now.Add(-10 * time.Hour),
		IsSaved:     true,
		SavedAt:     &savedOldAt,
	})
	unsaved := seedArticle(t, pool, feed, articleSpec{
		Title:       "Unsaved",
		ContentText: "Never saved.",
		PublishedAt: now.Add(-40 * time.Hour),
	})

	savedPage, err := svc.GetStream(ctx, model.StreamQuery{
		Scope:  "saved",
		Sort:   "chrono",
		Filter: "unread",
	})
	if err != nil {
		t.Fatalf("GetStream saved chrono: %v", err)
	}
	requireItemIDs(t, savedPage, []int64{savedNew, savedMid, savedOld})
	if slices.Contains(pageItemIDs(savedPage), unsaved) {
		t.Errorf("saved page contains unsaved article %d", unsaved)
	}
	if !savedPage.Items[1].IsRead {
		t.Error("saved page dropped filtered read state: saved middle should still be in place with IsRead=true")
	}
}

// TestStreamFeedScopeAndClusterFeedback covers the feed scope's flat article
// list and explicit cluster feedback overriding the member mean.
func TestStreamFeedScopeAndClusterFeedback(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	categoryID := insertID(t, pool, `INSERT INTO categories (name) VALUES ($1) RETURNING id`, "News")
	feedOne := seedFeed(t, pool, "Feed One")
	feedTwo := seedFeed(t, pool, "Feed Two")
	execSeed(t, pool,
		`UPDATE feeds SET category_id = $1, last_error = 'boom', error_count = 2, paused = true WHERE id = $2`,
		categoryID, feedOne)

	topicOne := seedTopic(t, pool, "topic-one", "Topic One")
	topicTwo := seedTopic(t, pool, "topic-two", "Topic Two")

	clusterOneA := seedArticle(t, pool, feedOne, articleSpec{
		Title:       "Cluster one A",
		ContentText: "A substantial report from the first outlet.",
		PublishedAt: now.Add(-2 * time.Hour),
	})
	clusterOneB := seedArticle(t, pool, feedOne, articleSpec{
		Title:       "Cluster one B",
		ContentText: "A shorter report from the same feed.",
		PublishedAt: now.Add(-3 * time.Hour),
	})
	standaloneUnread := seedArticle(t, pool, feedOne, articleSpec{
		Title:       "Standalone unread",
		ContentText: "Only this feed carried it.",
		PublishedAt: now.Add(-4 * time.Hour),
	})
	standaloneRead := seedArticle(t, pool, feedOne, articleSpec{
		Title:       "Standalone read",
		ContentText: "Already read.",
		PublishedAt: now.Add(-5 * time.Hour),
		IsRead:      true,
	})
	otherFeedArticle := seedArticle(t, pool, feedTwo, articleSpec{
		Title:       "Other feed article",
		ContentText: "Not part of feed one.",
		PublishedAt: now.Add(-6 * time.Hour),
	})
	dimmedMember := seedArticle(t, pool, feedTwo, articleSpec{
		Title:       "Dimmed cluster member",
		ContentText: "Member of a dimmed cluster.",
		PublishedAt: now.Add(-7 * time.Hour),
	})

	clusterOne := seedCluster(t, pool, "Cluster one", now.Add(-2*time.Hour), clusterOneA, clusterOneB)
	clusterTwo := seedCluster(t, pool, "Cluster two", now.Add(-7*time.Hour), dimmedMember)

	addArticleTopic(t, pool, clusterOneA, topicOne, 0.9)
	addArticleTopic(t, pool, standaloneUnread, topicOne, 0.8)
	addArticleTopic(t, pool, standaloneRead, topicOne, 0.7)
	addArticleTopic(t, pool, otherFeedArticle, topicTwo, 0.6)
	addArticleTopic(t, pool, dimmedMember, topicTwo, 0.5)
	setArticleScore(t, pool, clusterOneA, 0.5, false)
	setArticleScore(t, pool, clusterOneB, 0.1, false)
	addFeedback(t, pool, "cluster", clusterOne, 1)
	addFeedback(t, pool, "cluster", clusterTwo, -1)

	feedUnread, err := svc.GetStream(ctx, model.StreamQuery{Scope: "feed", ScopeID: feedOne, Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream feed unread: %v", err)
	}
	feedUnreadIDs := pageItemIDs(feedUnread)
	slices.Sort(feedUnreadIDs)
	wantFeedUnread := []int64{clusterOneA, clusterOneB, standaloneUnread}
	slices.Sort(wantFeedUnread)
	if !slices.Equal(feedUnreadIDs, wantFeedUnread) {
		t.Errorf("feed unread article IDs = %v, want %v", feedUnreadIDs, wantFeedUnread)
	}
	for _, item := range feedUnread.Items {
		if item.Kind != "article" {
			t.Errorf("feed scope item %d kind = %q, want article", item.ID, item.Kind)
		}
	}

	feedAll, err := svc.GetStream(ctx, model.StreamQuery{Scope: "feed", ScopeID: feedOne, Filter: "all"})
	if err != nil {
		t.Fatalf("GetStream feed all: %v", err)
	}
	feedAllIDs := pageItemIDs(feedAll)
	slices.Sort(feedAllIDs)
	wantFeedAll := []int64{clusterOneA, clusterOneB, standaloneUnread, standaloneRead}
	slices.Sort(wantFeedAll)
	if !slices.Equal(feedAllIDs, wantFeedAll) {
		t.Errorf("feed all article IDs = %v, want %v", feedAllIDs, wantFeedAll)
	}

	// Once every member of cluster one is read, topic scope filter=all still
	// includes it because a member is assigned to the topic.
	execSeed(t, pool, `UPDATE articles SET is_read = true WHERE `+pool.Dialect().InArray("id", "$1"),
		[]int64{clusterOneA, clusterOneB})

	topicAll, err := svc.GetStream(ctx, model.StreamQuery{Scope: "topic", ScopeID: topicOne, Filter: "all"})
	if err != nil {
		t.Fatalf("GetStream topic all: %v", err)
	}
	clusterItem := streamItem(t, topicAll, "cluster", clusterOne)
	if !clusterItem.IsRead {
		t.Error("cluster IsRead = false with every member read")
	}
	if clusterItem.FeedbackValue != 1 {
		t.Errorf("cluster FeedbackValue = %d, want 1", clusterItem.FeedbackValue)
	}
	if clusterItem.AffinityScore != 1 {
		t.Errorf("cluster AffinityScore = %v, want 1 from explicit feedback override", clusterItem.AffinityScore)
	}
	if clusterItem.IsDimmed {
		t.Error("cluster IsDimmed = true with positive explicit feedback and no dimmed members")
	}
	streamItem(t, topicAll, "article", standaloneUnread)
	streamItem(t, topicAll, "article", standaloneRead)

	topicUnread, err := svc.GetStream(ctx, model.StreamQuery{Scope: "topic", ScopeID: topicOne, Filter: "unread"})
	if err != nil {
		t.Fatalf("GetStream topic unread: %v", err)
	}
	requireItemIDs(t, topicUnread, []int64{standaloneUnread})

	allPage, err := svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "all", Sort: "ranked"})
	if err != nil {
		t.Fatalf("GetStream all ranked: %v", err)
	}
	dimmedCluster := streamItem(t, allPage, "cluster", clusterTwo)
	if !dimmedCluster.IsDimmed {
		t.Error("cluster IsDimmed = false with explicit cluster feedback -1")
	}
	if dimmedCluster.FeedbackValue != -1 {
		t.Errorf("dimmed cluster FeedbackValue = %d, want -1", dimmedCluster.FeedbackValue)
	}
	if dimmedCluster.AffinityScore != -1 {
		t.Errorf("dimmed cluster AffinityScore = %v, want -1", dimmedCluster.AffinityScore)
	}
	last := allPage.Items[len(allPage.Items)-1]
	if last.Kind != "cluster" || last.ID != clusterTwo {
		t.Errorf("last ranked item = %s %d, want the dimmed cluster %d", last.Kind, last.ID, clusterTwo)
	}

	sidebar, err := svc.GetSidebar(ctx)
	if err != nil {
		t.Fatalf("GetSidebar: %v", err)
	}
	feedRow := sidebarFeed(t, sidebar, feedOne)
	if feedRow.CategoryName != "News" {
		t.Errorf("feed CategoryName = %q, want News", feedRow.CategoryName)
	}
	if feedRow.LastError != "boom" {
		t.Errorf("feed LastError = %q, want boom", feedRow.LastError)
	}
	if feedRow.ErrorCount != 2 {
		t.Errorf("feed ErrorCount = %d, want 2", feedRow.ErrorCount)
	}
	if !feedRow.Paused {
		t.Error("feed Paused = false, want true")
	}
	if len(sidebar.Categories) != 1 || sidebar.Categories[0].ID != categoryID {
		t.Errorf("sidebar categories = %+v, want the seeded category", sidebar.Categories)
	}
}

// TestStreamCursorAndGetArticle covers cursor pagination, request validation,
// and the single-article view with derived scoring state.
func TestStreamCursorAndGetArticle(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feed := seedFeed(t, pool, "Cursor Feed")
	topic := seedTopic(t, pool, "topic-cursor", "Cursor Topic")

	articleIDs := make([]int64, 0, 5)
	for i := 0; i < 5; i++ {
		articleIDs = append(articleIDs, seedArticle(t, pool, feed, articleSpec{
			Title:       fmt.Sprintf("Cursor article %d", i),
			ContentText: fmt.Sprintf("Body text for cursor article %d.", i),
			PublishedAt: now.Add(-time.Duration(i+1) * time.Hour),
		}))
	}
	setArticleScore(t, pool, articleIDs[0], 0.4, false)
	addArticleTopic(t, pool, articleIDs[0], topic, 0.9)
	addFeedback(t, pool, "article", articleIDs[1], -1)

	query := model.StreamQuery{Scope: "all", Filter: "all", Sort: "chrono", Limit: 2}
	firstPage, err := svc.GetStream(ctx, query)
	if err != nil {
		t.Fatalf("GetStream first page: %v", err)
	}
	if !slices.Equal(pageItemIDs(firstPage), articleIDs[0:2]) {
		t.Fatalf("first page IDs = %v, want %v", pageItemIDs(firstPage), articleIDs[0:2])
	}
	if !firstPage.HasMore || firstPage.NextCursor == "" {
		t.Errorf("first page HasMore = %v NextCursor = %q, want more with a cursor", firstPage.HasMore, firstPage.NextCursor)
	}

	query.Cursor = firstPage.NextCursor
	secondPage, err := svc.GetStream(ctx, query)
	if err != nil {
		t.Fatalf("GetStream second page: %v", err)
	}
	if !slices.Equal(pageItemIDs(secondPage), articleIDs[2:4]) {
		t.Fatalf("second page IDs = %v, want %v", pageItemIDs(secondPage), articleIDs[2:4])
	}
	if !secondPage.HasMore || secondPage.NextCursor == "" {
		t.Errorf("second page HasMore = %v NextCursor = %q, want more with a cursor", secondPage.HasMore, secondPage.NextCursor)
	}

	query.Cursor = secondPage.NextCursor
	thirdPage, err := svc.GetStream(ctx, query)
	if err != nil {
		t.Fatalf("GetStream third page: %v", err)
	}
	if !slices.Equal(pageItemIDs(thirdPage), articleIDs[4:]) {
		t.Fatalf("third page IDs = %v, want %v", pageItemIDs(thirdPage), articleIDs[4:])
	}
	if thirdPage.HasMore || thirdPage.NextCursor != "" {
		t.Errorf("third page HasMore = %v NextCursor = %q, want final page", thirdPage.HasMore, thirdPage.NextCursor)
	}

	invalidQueries := []model.StreamQuery{
		{Scope: "", Filter: "all"},
		{Scope: "bogus", Filter: "all"},
		{Scope: "all", Sort: "bogus", Filter: "all"},
		{Scope: "all", Filter: "bogus"},
		{Scope: "topic", Filter: "all"},
		{Scope: "feed", Filter: "all"},
		{Scope: "all", Filter: "all", Cursor: "!!!!"},
	}
	for _, invalid := range invalidQueries {
		if _, err := svc.GetStream(ctx, invalid); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("GetStream(%+v) error = %v, want ErrInvalidInput", invalid, err)
		}
	}

	article, err := svc.GetArticle(ctx, articleIDs[0])
	if err != nil {
		t.Fatalf("GetArticle scored article: %v", err)
	}
	if article.FeedTitle != "Cursor Feed" {
		t.Errorf("GetArticle FeedTitle = %q, want Cursor Feed", article.FeedTitle)
	}
	if article.AffinityScore != 0.4 {
		t.Errorf("GetArticle AffinityScore = %v, want 0.4", article.AffinityScore)
	}
	if article.IsDimmed {
		t.Error("GetArticle IsDimmed = true, want false")
	}
	if article.FeedbackValue != 0 {
		t.Errorf("GetArticle FeedbackValue = %d, want 0", article.FeedbackValue)
	}
	if len(article.Topics) != 1 || article.Topics[0].ID != topic {
		t.Errorf("GetArticle Topics = %+v, want the seeded topic", article.Topics)
	}

	dimmedArticle, err := svc.GetArticle(ctx, articleIDs[1])
	if err != nil {
		t.Fatalf("GetArticle dimmed article: %v", err)
	}
	if dimmedArticle.AffinityScore != -1 {
		t.Errorf("GetArticle dimmed AffinityScore = %v, want -1", dimmedArticle.AffinityScore)
	}
	if !dimmedArticle.IsDimmed {
		t.Error("GetArticle dimmed IsDimmed = false, want true")
	}
	if dimmedArticle.FeedbackValue != -1 {
		t.Errorf("GetArticle dimmed FeedbackValue = %d, want -1", dimmedArticle.FeedbackValue)
	}

	if _, err := svc.GetArticle(ctx, 999999999); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("GetArticle missing error = %v, want ErrNotFound", err)
	}
}

// TestStreamListingUsesCompactSnippetsAndFilterAllPagination proves stream
// rows carry a bounded snippet rather than the whole article body, and that
// filter=all pagination walks a flat stream in order.
func TestStreamListingUsesCompactSnippetsAndFilterAllPagination(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feed := seedFeed(t, pool, "Snippet Feed")

	longText := strings.Repeat("Long article body sentence. ", 300)
	longArticle := insertID(t, pool, `
		INSERT INTO articles (feed_id, guid, url, title, content_html, content_text, published_at)
		VALUES ($1, 'long-guid', 'https://example.com/long', 'Long article', $2, $2, $3)
		RETURNING id`,
		feed, longText, now.Add(-time.Hour))

	wantOrder := []int64{longArticle}
	for i := 0; i < 6; i++ {
		id := seedArticle(t, pool, feed, articleSpec{
			Title:       fmt.Sprintf("Short article %d", i),
			ContentText: fmt.Sprintf("Short body %d.", i),
			PublishedAt: now.Add(-time.Duration(i+2) * time.Hour),
		})
		wantOrder = append(wantOrder, id)
	}

	page, err := svc.GetStream(ctx, model.StreamQuery{
		Scope: "feed", ScopeID: feed, Filter: "all", Sort: "chrono",
	})
	if err != nil {
		t.Fatalf("GetStream feed chrono: %v", err)
	}
	item := streamItem(t, page, "article", longArticle)
	if want := longText[:360]; item.Snippet != want {
		t.Errorf("stream item Snippet = %q, want the first 360 characters of the body", item.Snippet)
	}
	if len(item.Snippet) != 360 {
		t.Errorf("stream item Snippet length = %d, want 360", len(item.Snippet))
	}

	got := []int64{}
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		page, err := svc.GetStream(ctx, model.StreamQuery{
			Scope: "all", Filter: "all", Sort: "chrono", Limit: 3, Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("GetStream all chrono page %d: %v", pages, err)
		}
		got = append(got, pageItemIDs(page)...)
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if !slices.Equal(got, wantOrder) {
		t.Errorf("filter=all page IDs = %v, want %v", got, wantOrder)
	}
}

// TestStreamClusterMemberSnippetsPreviewHTMLAndLeadImage proves the river
// payload carries member snippets, inline previews for short posts, and lead
// images for the final page without exposing full article bodies.
func TestStreamClusterMemberSnippetsPreviewHTMLAndLeadImage(t *testing.T) {
	pool := db.NewTestPool(t)
	ctx := context.Background()
	svc := service.NewStreamService(pool)

	now := time.Now().UTC()
	feed := seedFeed(t, pool, "River Feed")

	pixelURL := "https://cdn.example.com/tracking-pixel.gif"
	memberOneHTML := `<p>First outlet coverage.</p><img src="` + pixelURL + `" width="1" height="1">`
	heroURL := "https://cdn.example.com/cluster-hero.jpg"
	memberTwoHTML := `<p>Second outlet coverage with a hero photo.</p><img src="` + heroURL + `" width="800" height="450" alt="hero">`

	memberOne := seedArticle(t, pool, feed, articleSpec{
		Title:       "Cluster member with a pixel",
		ContentText: "The first outlet covers the shared event with a tracking pixel.",
		ContentHTML: memberOneHTML,
		PublishedAt: now.Add(-2 * time.Hour),
	})
	memberTwo := seedArticle(t, pool, feed, articleSpec{
		Title:       "Cluster member with a hero image",
		ContentText: "The second outlet covers the shared event with a real hero photograph.",
		ContentHTML: memberTwoHTML,
		PublishedAt: now.Add(-90 * time.Minute),
	})
	clusterID := seedCluster(t, pool, "Shared event", now.Add(-90*time.Minute), memberOne, memberTwo)

	shortText := strings.Repeat("Linkblog. ", 19) + "Last link." // exactly 200 characters
	thumbURL := "https://cdn.example.com/linkblog-thumb.jpg"
	shortHTML := `<p>Quick link: <a href="https://example.net/story">this story</a>.</p>` +
		`<img src="` + thumbURL + `" width="640" height="360">`
	shortID := seedArticle(t, pool, feed, articleSpec{
		Title:       "Short linkblog",
		ContentText: shortText,
		ContentHTML: shortHTML,
		PublishedAt: now.Add(-30 * time.Minute),
	})

	longText := strings.Repeat("Longform essay body sentence. ", 100) // exactly 3000 characters
	essayURL := "https://cdn.example.com/essay-hero.jpg"
	longHTML := strings.Repeat("<p>"+strings.Repeat("x", 90)+"</p>", 85) +
		`<img src="` + essayURL + `" width="1200" height="630">`
	longID := seedArticle(t, pool, feed, articleSpec{
		Title:       "Long essay",
		ContentText: longText,
		ContentHTML: longHTML,
		PublishedAt: now.Add(-3 * time.Hour),
	})

	page, err := svc.GetStream(ctx, model.StreamQuery{Scope: "all", Filter: "all"})
	if err != nil {
		t.Fatalf("GetStream all/all: %v", err)
	}

	clusterItem := streamItem(t, page, "cluster", clusterID)
	if clusterItem.ImageURL != heroURL {
		t.Errorf("cluster ImageURL = %q, want the member hero image %q", clusterItem.ImageURL, heroURL)
	}
	if len(clusterItem.Articles) != 2 {
		t.Fatalf("cluster member count = %d, want 2", len(clusterItem.Articles))
	}
	membersByID := make(map[int64]model.Article, len(clusterItem.Articles))
	for _, member := range clusterItem.Articles {
		if member.Snippet == "" {
			t.Errorf("cluster member %d Snippet is empty", member.ID)
		}
		if member.ContentHTML != "" {
			t.Errorf("cluster member %d ContentHTML = %q, want empty in the stream payload", member.ID, member.ContentHTML)
		}
		membersByID[member.ID] = member
	}
	if got := membersByID[memberOne].ImageURL; got != "" {
		t.Errorf("pixel-only member ImageURL = %q, want empty", got)
	}
	if got := membersByID[memberTwo].ImageURL; got != heroURL {
		t.Errorf("hero member ImageURL = %q, want %q", got, heroURL)
	}

	shortItem := streamItem(t, page, "article", shortID)
	if shortItem.PreviewHTML == "" {
		t.Error("short linkblog PreviewHTML is empty")
	}
	if shortItem.PreviewHTML != shortHTML {
		t.Errorf("short linkblog PreviewHTML = %q, want %q", shortItem.PreviewHTML, shortHTML)
	}
	if shortItem.ImageURL != thumbURL {
		t.Errorf("short linkblog ImageURL = %q, want %q", shortItem.ImageURL, thumbURL)
	}
	if shortItem.Snippet != shortText {
		t.Errorf("short linkblog Snippet = %q, want %q", shortItem.Snippet, shortText)
	}

	longItem := streamItem(t, page, "article", longID)
	if longItem.PreviewHTML != "" {
		t.Errorf("long essay PreviewHTML length = %d, want empty", len(longItem.PreviewHTML))
	}
	if longItem.Snippet == "" {
		t.Error("long essay Snippet is empty")
	}
	if len(longItem.Snippet) != 360 {
		t.Errorf("long essay Snippet length = %d, want 360", len(longItem.Snippet))
	}
	if longItem.ImageURL != essayURL {
		t.Errorf("long essay ImageURL = %q, want %q", longItem.ImageURL, essayURL)
	}

	shortArticle, err := svc.GetArticle(ctx, shortID)
	if err != nil {
		t.Fatalf("GetArticle short linkblog: %v", err)
	}
	if shortArticle.ImageURL != thumbURL {
		t.Errorf("GetArticle short linkblog ImageURL = %q, want %q", shortArticle.ImageURL, thumbURL)
	}
	longArticle, err := svc.GetArticle(ctx, longID)
	if err != nil {
		t.Fatalf("GetArticle long essay: %v", err)
	}
	if longArticle.ImageURL != essayURL {
		t.Errorf("GetArticle long essay ImageURL = %q, want %q", longArticle.ImageURL, essayURL)
	}
}
