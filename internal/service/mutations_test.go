package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/service"
)

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

func insertFeed(t *testing.T, ctx context.Context, pool db.DB, url string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO feeds (kind, url, title) VALUES ('rss', $1, $2) RETURNING id`,
		url, "Feed "+url).Scan(&id); err != nil {
		t.Fatalf("insert feed %q: %v", url, err)
	}
	return id
}

type articleSeed struct {
	guid        string
	publishedAt time.Time
	isRead      bool
}

func insertArticle(t *testing.T, ctx context.Context, pool db.DB, feedID int64, seed articleSeed) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(ctx, `
		INSERT INTO articles (feed_id, guid, url, title, published_at, is_read, read_at)
		VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $6 THEN now() ELSE NULL END)
		RETURNING id`,
		feedID, seed.guid, "https://example.com/"+seed.guid, "Article "+seed.guid,
		seed.publishedAt, seed.isRead).Scan(&id)
	if err != nil {
		t.Fatalf("insert article %q: %v", seed.guid, err)
	}
	return id
}

type articleState struct {
	isRead         bool
	readAt         *time.Time
	isSaved        bool
	savedAt        *time.Time
	stateUpdatedAt time.Time
}

func loadArticleState(t *testing.T, ctx context.Context, pool db.DB, articleID int64) articleState {
	t.Helper()
	var state articleState
	if err := pool.QueryRow(ctx, `
		SELECT is_read, read_at, is_saved, saved_at, state_updated_at
		FROM articles WHERE id = $1`, articleID).
		Scan(&state.isRead, &state.readAt, &state.isSaved, &state.savedAt, &state.stateUpdatedAt); err != nil {
		t.Fatalf("load article %d state: %v", articleID, err)
	}
	return state
}

func insertCluster(t *testing.T, ctx context.Context, pool db.DB, memberIDs []int64) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO story_clusters (headline, first_published_at, last_published_at, article_count)
		VALUES ('Test cluster', now(), now(), $1)
		RETURNING id`, len(memberIDs)).Scan(&id); err != nil {
		t.Fatalf("insert cluster: %v", err)
	}
	for _, articleID := range memberIDs {
		if _, err := pool.Exec(ctx, `
			INSERT INTO story_cluster_articles (cluster_id, article_id) VALUES ($1, $2)`,
			id, articleID); err != nil {
			t.Fatalf("add article %d to cluster %d: %v", articleID, id, err)
		}
	}
	return id
}

func insertTopic(t *testing.T, ctx context.Context, pool db.DB, slug string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO topics (slug, name, description) VALUES ($1, $2, 'Test topic') RETURNING id`,
		slug, "Topic "+slug).Scan(&id); err != nil {
		t.Fatalf("insert topic %q: %v", slug, err)
	}
	return id
}

func assignTopic(t *testing.T, ctx context.Context, pool db.DB, articleID, topicID int64) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO article_topics (article_id, topic_id, confidence) VALUES ($1, $2, 0.9)`,
		articleID, topicID); err != nil {
		t.Fatalf("assign article %d to topic %d: %v", articleID, topicID, err)
	}
}

func feedbackValue(t *testing.T, ctx context.Context, pool db.DB, targetType string, targetID int64) (int16, bool) {
	t.Helper()
	var value int16
	err := pool.QueryRow(ctx,
		`SELECT value FROM feedback WHERE target_type = $1 AND target_id = $2`,
		targetType, targetID).Scan(&value)
	if errors.Is(err, db.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("load %s %d feedback: %v", targetType, targetID, err)
	}
	return value, true
}

func TestClusterReadUpdatesAllMembersAndStateUpdatedAt(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	pool := db.NewTestPool(t)
	svc := service.NewMutationService(pool, nil)

	feedID := insertFeed(t, ctx, pool, "https://cluster.example/feed")
	base := time.Now().UTC().Add(-2 * time.Hour)
	articleIDs := []int64{
		insertArticle(t, ctx, pool, feedID, articleSeed{guid: "cluster-a", publishedAt: base, isRead: false}),
		insertArticle(t, ctx, pool, feedID, articleSeed{guid: "cluster-b", publishedAt: base.Add(time.Minute), isRead: false}),
		insertArticle(t, ctx, pool, feedID, articleSeed{guid: "cluster-c", publishedAt: base.Add(2 * time.Minute), isRead: false}),
	}
	clusterID := insertCluster(t, ctx, pool, articleIDs)

	if _, err := pool.Exec(ctx,
		`UPDATE articles SET state_updated_at = `+pool.Dialect().AddSeconds("now()", "-3600")+` WHERE `+pool.Dialect().InArray("id", "$1"),
		articleIDs); err != nil {
		t.Fatalf("age state_updated_at: %v", err)
	}
	before := make(map[int64]time.Time, len(articleIDs))
	for _, id := range articleIDs {
		before[id] = loadArticleState(t, ctx, pool, id).stateUpdatedAt
	}

	want := slices.Clone(articleIDs)
	slices.Sort(want)

	got, err := svc.SetClusterRead(ctx, clusterID, true)
	if err != nil {
		t.Fatalf("SetClusterRead(true): %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SetClusterRead(true) ids = %v, want %v", got, want)
	}
	for _, id := range want {
		state := loadArticleState(t, ctx, pool, id)
		if !state.isRead {
			t.Errorf("article %d is_read = false after SetClusterRead(true), want true", id)
		}
		if state.readAt == nil {
			t.Errorf("article %d read_at = NULL after SetClusterRead(true), want a timestamp", id)
		}
		if !state.stateUpdatedAt.After(before[id]) {
			t.Errorf("article %d state_updated_at = %v, want after %v", id, state.stateUpdatedAt, before[id])
		}
	}

	got, err = svc.SetClusterRead(ctx, clusterID, false)
	if err != nil {
		t.Fatalf("SetClusterRead(false): %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SetClusterRead(false) ids = %v, want %v", got, want)
	}
	for _, id := range want {
		state := loadArticleState(t, ctx, pool, id)
		if state.isRead {
			t.Errorf("article %d is_read = true after SetClusterRead(false), want false", id)
		}
		if state.readAt != nil {
			t.Errorf("article %d read_at = %v after SetClusterRead(false), want NULL", id, state.readAt)
		}
	}

	if _, err := svc.SetClusterRead(ctx, int64(1)<<62, true); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("SetClusterRead(unknown cluster) error = %v, want ErrNotFound", err)
	}

	emptyClusterID := insertCluster(t, ctx, pool, nil)
	emptyIDs, err := svc.SetClusterRead(ctx, emptyClusterID, true)
	if err != nil {
		t.Fatalf("SetClusterRead(empty cluster): %v", err)
	}
	if emptyIDs == nil {
		t.Error("SetClusterRead(empty cluster) ids = nil, want an empty slice")
	}
	if len(emptyIDs) != 0 {
		t.Errorf("SetClusterRead(empty cluster) ids = %v, want none", emptyIDs)
	}
}

func TestMarkStreamReadReturnsOnlyNewlyReadIDsForUndo(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	pool := db.NewTestPool(t)
	svc := service.NewMutationService(pool, nil)

	feedID := insertFeed(t, ctx, pool, "https://topic.example/feed")
	before := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	old := before.Add(-time.Hour)
	after := before.Add(time.Hour)

	readIDs := []int64{
		insertArticle(t, ctx, pool, feedID, articleSeed{guid: "read-1", publishedAt: old, isRead: true}),
		insertArticle(t, ctx, pool, feedID, articleSeed{guid: "read-2", publishedAt: old, isRead: true}),
	}
	directUnreadID := insertArticle(t, ctx, pool, feedID, articleSeed{guid: "unread-direct", publishedAt: old, isRead: false})
	taggedClusterMemberID := insertArticle(t, ctx, pool, feedID, articleSeed{guid: "cluster-tagged", publishedAt: old, isRead: false})
	untaggedClusterMemberID := insertArticle(t, ctx, pool, feedID, articleSeed{guid: "cluster-untagged", publishedAt: old, isRead: false})
	untaggedOtherClusterID := insertArticle(t, ctx, pool, feedID, articleSeed{guid: "other-cluster", publishedAt: old, isRead: false})
	afterID := insertArticle(t, ctx, pool, feedID, articleSeed{guid: "after-before", publishedAt: after, isRead: false})

	topicID := insertTopic(t, ctx, pool, "mark-stream-topic")
	for _, id := range []int64{readIDs[0], readIDs[1], directUnreadID, taggedClusterMemberID, afterID} {
		assignTopic(t, ctx, pool, id, topicID)
	}
	insertCluster(t, ctx, pool, []int64{taggedClusterMemberID, untaggedClusterMemberID})
	insertCluster(t, ctx, pool, []int64{untaggedOtherClusterID})

	want := []int64{directUnreadID, taggedClusterMemberID, untaggedClusterMemberID}
	slices.Sort(want)

	got, err := svc.MarkStreamRead(ctx, "topic", topicID, before)
	if err != nil {
		t.Fatalf("MarkStreamRead(topic): %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("MarkStreamRead(topic) ids = %v, want %v", got, want)
	}
	for _, id := range want {
		state := loadArticleState(t, ctx, pool, id)
		if !state.isRead {
			t.Errorf("article %d is_read = false after MarkStreamRead, want true", id)
		}
		if state.readAt == nil {
			t.Errorf("article %d read_at = NULL after MarkStreamRead, want a timestamp", id)
		}
	}
	for _, id := range readIDs {
		state := loadArticleState(t, ctx, pool, id)
		if !state.isRead {
			t.Errorf("already-read article %d became unread after MarkStreamRead", id)
		}
	}
	for _, id := range []int64{afterID, untaggedOtherClusterID} {
		state := loadArticleState(t, ctx, pool, id)
		if state.isRead {
			t.Errorf("article %d is_read = true after MarkStreamRead, want false", id)
		}
		if state.readAt != nil {
			t.Errorf("article %d read_at = %v after MarkStreamRead, want NULL", id, state.readAt)
		}
	}

	restored, err := svc.SetArticlesReadBulk(ctx, got, false)
	if err != nil {
		t.Fatalf("SetArticlesReadBulk(undo): %v", err)
	}
	if restored != len(want) {
		t.Fatalf("SetArticlesReadBulk(undo) restored %d articles, want %d", restored, len(want))
	}
	for _, id := range want {
		state := loadArticleState(t, ctx, pool, id)
		if state.isRead {
			t.Errorf("article %d is_read = true after undo, want false", id)
		}
		if state.readAt != nil {
			t.Errorf("article %d read_at = %v after undo, want NULL", id, state.readAt)
		}
	}
	for _, id := range readIDs {
		if state := loadArticleState(t, ctx, pool, id); !state.isRead {
			t.Errorf("originally read article %d is_read = false after undo, want true", id)
		}
	}
	for _, id := range []int64{afterID, untaggedOtherClusterID} {
		if state := loadArticleState(t, ctx, pool, id); state.isRead {
			t.Errorf("article %d is_read = true after undo, want false", id)
		}
	}

	invalidScopes := []struct {
		name    string
		scope   string
		scopeID int64
	}{
		{name: "saved is not markable", scope: "saved", scopeID: 1},
		{name: "unknown scope", scope: "bogus", scopeID: 1},
		{name: "topic without a scope id", scope: "topic", scopeID: 0},
		{name: "feed without a scope id", scope: "feed", scopeID: 0},
	}
	for _, tc := range invalidScopes {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.MarkStreamRead(ctx, tc.scope, tc.scopeID, before); !errors.Is(err, service.ErrInvalidInput) {
				t.Fatalf("MarkStreamRead(%q, %d) error = %v, want ErrInvalidInput", tc.scope, tc.scopeID, err)
			}
		})
	}
}

func TestMarkStreamReadAllAndFeedScopes(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	pool := db.NewTestPool(t)
	svc := service.NewMutationService(pool, nil)

	feedA := insertFeed(t, ctx, pool, "https://all-feed-a.example/feed")
	feedB := insertFeed(t, ctx, pool, "https://all-feed-b.example/feed")
	before := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	old := before.Add(-time.Hour)
	future := time.Now().UTC().Add(time.Hour)

	feedAUnread := insertArticle(t, ctx, pool, feedA, articleSeed{guid: "feed-a-unread", publishedAt: old, isRead: false})
	feedARead := insertArticle(t, ctx, pool, feedA, articleSeed{guid: "feed-a-read", publishedAt: old, isRead: true})
	feedBUnread := insertArticle(t, ctx, pool, feedB, articleSeed{guid: "feed-b-unread", publishedAt: old, isRead: false})
	feedBFuture := insertArticle(t, ctx, pool, feedB, articleSeed{guid: "feed-b-future", publishedAt: future, isRead: false})

	got, err := svc.MarkStreamRead(ctx, "feed", feedB, before)
	if err != nil {
		t.Fatalf("MarkStreamRead(feed): %v", err)
	}
	if want := []int64{feedBUnread}; !slices.Equal(got, want) {
		t.Fatalf("MarkStreamRead(feed) ids = %v, want %v", got, want)
	}
	if state := loadArticleState(t, ctx, pool, feedAUnread); state.isRead {
		t.Error("MarkStreamRead(feed) marked an article in another feed")
	}
	if state := loadArticleState(t, ctx, pool, feedBFuture); state.isRead {
		t.Error("MarkStreamRead(feed) marked an article published after before")
	}
	if state := loadArticleState(t, ctx, pool, feedARead); !state.isRead {
		t.Error("MarkStreamRead(feed) changed an already-read article")
	}

	got, err = svc.MarkStreamRead(ctx, "all", 0, before)
	if err != nil {
		t.Fatalf("MarkStreamRead(all): %v", err)
	}
	if want := []int64{feedAUnread}; !slices.Equal(got, want) {
		t.Fatalf("MarkStreamRead(all) ids = %v, want %v", got, want)
	}
	if state := loadArticleState(t, ctx, pool, feedBFuture); state.isRead {
		t.Error("MarkStreamRead(all) marked an article published after before")
	}

	nowOld := insertArticle(t, ctx, pool, feedA, articleSeed{
		guid: "now-old", publishedAt: time.Now().UTC().Add(-time.Minute), isRead: false})
	nowFuture := insertArticle(t, ctx, pool, feedB, articleSeed{
		guid: "now-future", publishedAt: time.Now().UTC().Add(time.Hour), isRead: false})

	got, err = svc.MarkStreamRead(ctx, "all", 0, time.Time{})
	if err != nil {
		t.Fatalf("MarkStreamRead(all, zero before): %v", err)
	}
	if want := []int64{nowOld}; !slices.Equal(got, want) {
		t.Fatalf("MarkStreamRead(all, zero before) ids = %v, want %v", got, want)
	}
	if state := loadArticleState(t, ctx, pool, nowFuture); state.isRead {
		t.Error("MarkStreamRead(all, zero before) marked an article published in the future")
	}
}

type recordingRanker struct {
	pool         db.DB
	dimArticleID int64
	calls        int
	failWith     error
}

var _ model.ScoreRecomputer = (*recordingRanker)(nil)

func (r *recordingRanker) RecomputeRecent(ctx context.Context) error {
	r.calls++
	if r.failWith != nil {
		return r.failWith
	}
	if r.dimArticleID == 0 {
		return nil
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO article_scores (article_id, is_dimmed)
		VALUES ($1, EXISTS (
			SELECT 1 FROM feedback
			WHERE target_type = 'article' AND target_id = $1 AND value = -1
		))
		ON CONFLICT (article_id) DO UPDATE
		SET is_dimmed = EXCLUDED.is_dimmed, updated_at = now()`, r.dimArticleID); err != nil {
		return fmt.Errorf("recompute article score: %w", err)
	}
	return nil
}

func TestSetFeedbackUpsertClearAndSoftDim(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	pool := db.NewTestPool(t)

	feedID := insertFeed(t, ctx, pool, "https://feedback.example/feed")
	articleID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "feedback-article", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})
	memberID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "feedback-cluster-member", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})
	clusterID := insertCluster(t, ctx, pool, []int64{memberID})
	topicID := insertTopic(t, ctx, pool, "feedback-topic")

	errRankerDown := errors.New("ranker down")
	ranker := &recordingRanker{pool: pool, dimArticleID: articleID}
	svc := service.NewMutationService(pool, ranker)

	assertCalls := func(want int) {
		t.Helper()
		if ranker.calls != want {
			t.Fatalf("ranker calls = %d, want %d", ranker.calls, want)
		}
	}

	isDimmed, err := svc.SetFeedback(ctx, "article", articleID, -1)
	if err != nil {
		t.Fatalf("SetFeedback(article, -1): %v", err)
	}
	if !isDimmed {
		t.Error("SetFeedback(article, -1) isDimmed = false, want true")
	}
	assertCalls(1)
	if value, ok := feedbackValue(t, ctx, pool, "article", articleID); !ok || value != -1 {
		t.Errorf("article feedback = (%d, %t), want (-1, true)", value, ok)
	}
	if state := loadArticleState(t, ctx, pool, articleID); state.isRead {
		t.Error("SetFeedback(article, -1) set articles.is_read = true, want it untouched")
	}

	isDimmed, err = svc.SetFeedback(ctx, "article", articleID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(article, 0): %v", err)
	}
	if isDimmed {
		t.Error("SetFeedback(article, 0) isDimmed = true, want false after score dimming clears")
	}
	assertCalls(2)
	if _, ok := feedbackValue(t, ctx, pool, "article", articleID); ok {
		t.Error("SetFeedback(article, 0) left the feedback row in place, want it deleted")
	}
	if state := loadArticleState(t, ctx, pool, articleID); state.isRead {
		t.Error("SetFeedback(article, 0) set articles.is_read = true, want it untouched")
	}

	isDimmed, err = svc.SetFeedback(ctx, "cluster", clusterID, -1)
	if err != nil {
		t.Fatalf("SetFeedback(cluster, -1): %v", err)
	}
	if !isDimmed {
		t.Error("SetFeedback(cluster, -1) isDimmed = false, want true from explicit cluster feedback")
	}
	assertCalls(3)
	if value, ok := feedbackValue(t, ctx, pool, "cluster", clusterID); !ok || value != -1 {
		t.Errorf("cluster feedback = (%d, %t), want (-1, true)", value, ok)
	}
	if state := loadArticleState(t, ctx, pool, memberID); state.isRead {
		t.Error("SetFeedback(cluster, -1) set a member articles.is_read = true, want it untouched")
	}

	isDimmed, err = svc.SetFeedback(ctx, "cluster", clusterID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(cluster, 0): %v", err)
	}
	if isDimmed {
		t.Error("SetFeedback(cluster, 0) isDimmed = true, want false with no remaining dimming")
	}
	assertCalls(4)
	if _, ok := feedbackValue(t, ctx, pool, "cluster", clusterID); ok {
		t.Error("SetFeedback(cluster, 0) left the feedback row in place, want it deleted")
	}

	isDimmed, err = svc.SetFeedback(ctx, "article", memberID, -1)
	if err != nil {
		t.Fatalf("SetFeedback(member article, -1): %v", err)
	}
	if !isDimmed {
		t.Error("SetFeedback(member article, -1) isDimmed = false, want true")
	}
	assertCalls(5)

	// A cluster with an article whose explicit feedback is -1 must stay dimmed
	// even when the cluster itself has no feedback row.
	isDimmed, err = svc.SetFeedback(ctx, "cluster", clusterID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(cluster, 0) with dimmed member: %v", err)
	}
	if !isDimmed {
		t.Error("cluster isDimmed = false with a member article feedback of -1, want true")
	}
	assertCalls(6)

	// Topic dimming works without a ranker, and value 0 clears it.
	plain := service.NewMutationService(pool, nil)
	isDimmed, err = plain.SetFeedback(ctx, "topic", topicID, -1)
	if err != nil {
		t.Fatalf("SetFeedback(topic, -1) without ranker: %v", err)
	}
	if !isDimmed {
		t.Error("SetFeedback(topic, -1) isDimmed = false, want true")
	}
	isDimmed, err = plain.SetFeedback(ctx, "topic", topicID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(topic, 0) without ranker: %v", err)
	}
	if isDimmed {
		t.Error("SetFeedback(topic, 0) isDimmed = true, want false")
	}

	invalidInputs := []struct {
		name       string
		targetType string
		targetID   int64
		value      int
	}{
		{name: "value above range", targetType: "article", targetID: articleID, value: 2},
		{name: "value below range", targetType: "article", targetID: articleID, value: -2},
		{name: "unsupported target type", targetType: "feed", targetID: articleID, value: 1},
		{name: "empty target type", targetType: "", targetID: articleID, value: 1},
	}
	for _, tc := range invalidInputs {
		t.Run(tc.name, func(t *testing.T) {
			isDimmed, err := svc.SetFeedback(ctx, tc.targetType, tc.targetID, tc.value)
			if !errors.Is(err, service.ErrInvalidInput) {
				t.Fatalf("SetFeedback(%q, %d, %d) error = %v, want ErrInvalidInput", tc.targetType, tc.targetID, tc.value, err)
			}
			if isDimmed {
				t.Error("invalid SetFeedback returned isDimmed = true, want false")
			}
		})
	}
	assertCalls(6)

	missingTargets := []struct {
		name       string
		targetType string
	}{
		{name: "article", targetType: "article"},
		{name: "cluster", targetType: "cluster"},
		{name: "topic", targetType: "topic"},
	}
	for _, tc := range missingTargets {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.SetFeedback(ctx, tc.targetType, int64(1)<<62, -1); !errors.Is(err, service.ErrNotFound) {
				t.Fatalf("SetFeedback(missing %s) error = %v, want ErrNotFound", tc.targetType, err)
			}
		})
	}
	assertCalls(6)

	ranker.failWith = errRankerDown
	isDimmed, err = svc.SetFeedback(ctx, "article", articleID, 1)
	if err == nil {
		t.Fatal("SetFeedback with failing ranker returned nil error")
	}
	if !errors.Is(err, errRankerDown) {
		t.Errorf("SetFeedback with failing ranker error = %v, want it to wrap %v", err, errRankerDown)
	}
	if isDimmed {
		t.Error("SetFeedback with failing ranker isDimmed = true, want false")
	}

	// An article with neither a score row nor feedback is not dimmed.
	freshID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "feedback-fresh", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})
	isDimmed, err = plain.SetFeedback(ctx, "article", freshID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(fresh article, 0): %v", err)
	}
	if isDimmed {
		t.Error("SetFeedback(fresh article, 0) isDimmed = true, want false with no score or feedback rows")
	}

	// A dimmed member article_scores row dims its cluster.
	if _, err := plain.SetFeedback(ctx, "article", memberID, 0); err != nil {
		t.Fatalf("SetFeedback(member article, 0): %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO article_scores (article_id, is_dimmed) VALUES ($1, true)
		ON CONFLICT (article_id) DO UPDATE SET is_dimmed = true, updated_at = now()`,
		memberID); err != nil {
		t.Fatalf("dim member article score: %v", err)
	}
	isDimmed, err = plain.SetFeedback(ctx, "cluster", clusterID, 0)
	if err != nil {
		t.Fatalf("SetFeedback(cluster, 0) with dimmed member score: %v", err)
	}
	if !isDimmed {
		t.Error("cluster isDimmed = false with a dimmed member article score, want true")
	}
}

func TestSetArticleReadAndSaved(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()
	pool := db.NewTestPool(t)
	svc := service.NewMutationService(pool, nil)

	feedID := insertFeed(t, ctx, pool, "https://article-state.example/feed")
	firstID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "state-a", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})
	secondID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "state-b", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})
	untouchedID := insertArticle(t, ctx, pool, feedID,
		articleSeed{guid: "state-c", publishedAt: time.Now().UTC().Add(-time.Hour), isRead: false})

	if _, err := pool.Exec(ctx,
		`UPDATE articles SET state_updated_at = `+pool.Dialect().AddSeconds("now()", "-3600")+` WHERE id = $1`, firstID); err != nil {
		t.Fatalf("age state_updated_at: %v", err)
	}
	before := loadArticleState(t, ctx, pool, firstID).stateUpdatedAt

	if err := svc.SetArticleRead(ctx, firstID, true); err != nil {
		t.Fatalf("SetArticleRead(true): %v", err)
	}
	state := loadArticleState(t, ctx, pool, firstID)
	if !state.isRead {
		t.Error("SetArticleRead(true) left is_read = false")
	}
	if state.readAt == nil {
		t.Error("SetArticleRead(true) left read_at = NULL")
	}
	if !state.stateUpdatedAt.After(before) {
		t.Errorf("SetArticleRead(true) state_updated_at = %v, want after %v", state.stateUpdatedAt, before)
	}

	if err := svc.SetArticleSaved(ctx, firstID, true); err != nil {
		t.Fatalf("SetArticleSaved(true): %v", err)
	}
	state = loadArticleState(t, ctx, pool, firstID)
	if !state.isSaved {
		t.Error("SetArticleSaved(true) left is_saved = false")
	}
	if state.savedAt == nil {
		t.Error("SetArticleSaved(true) left saved_at = NULL")
	}
	if !state.isRead {
		t.Error("SetArticleSaved(true) cleared is_read, want it untouched")
	}

	if err := svc.SetArticleSaved(ctx, firstID, false); err != nil {
		t.Fatalf("SetArticleSaved(false): %v", err)
	}
	state = loadArticleState(t, ctx, pool, firstID)
	if state.isSaved {
		t.Error("SetArticleSaved(false) left is_saved = true")
	}
	if state.savedAt != nil {
		t.Error("SetArticleSaved(false) left saved_at set")
	}
	if !state.isRead {
		t.Error("SetArticleSaved(false) cleared is_read, want it untouched")
	}

	if err := svc.SetArticleSaved(ctx, secondID, true); err != nil {
		t.Fatalf("SetArticleSaved(second, true): %v", err)
	}
	if err := svc.SetArticleRead(ctx, secondID, true); err != nil {
		t.Fatalf("SetArticleRead(second, true): %v", err)
	}
	if err := svc.SetArticleRead(ctx, secondID, false); err != nil {
		t.Fatalf("SetArticleRead(second, false): %v", err)
	}
	state = loadArticleState(t, ctx, pool, secondID)
	if state.isRead {
		t.Error("SetArticleRead(false) left is_read = true")
	}
	if state.readAt != nil {
		t.Error("SetArticleRead(false) left read_at set")
	}
	if !state.isSaved {
		t.Error("SetArticleRead(false) cleared is_saved, want it untouched")
	}

	missingID := int64(1) << 62
	if err := svc.SetArticleRead(ctx, missingID, true); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("SetArticleRead(missing) error = %v, want ErrNotFound", err)
	}
	if err := svc.SetArticleSaved(ctx, missingID, true); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("SetArticleSaved(missing) error = %v, want ErrNotFound", err)
	}

	if count, err := svc.SetArticlesReadBulk(ctx, nil, true); err != nil || count != 0 {
		t.Errorf("SetArticlesReadBulk(nil) = (%d, %v), want (0, nil)", count, err)
	}
	if count, err := svc.SetArticlesReadBulk(ctx, []int64{}, true); err != nil || count != 0 {
		t.Errorf("SetArticlesReadBulk(empty) = (%d, %v), want (0, nil)", count, err)
	}

	count, err := svc.SetArticlesReadBulk(ctx, []int64{firstID, secondID}, true)
	if err != nil {
		t.Fatalf("SetArticlesReadBulk(both, true): %v", err)
	}
	if count != 2 {
		t.Fatalf("SetArticlesReadBulk(both, true) affected %d articles, want 2", count)
	}
	if state := loadArticleState(t, ctx, pool, firstID); !state.isRead {
		t.Error("SetArticlesReadBulk(both, true) left the first article unread")
	}
	if state := loadArticleState(t, ctx, pool, secondID); !state.isRead {
		t.Error("SetArticlesReadBulk(both, true) left the second article unread")
	}
	if state := loadArticleState(t, ctx, pool, untouchedID); state.isRead {
		t.Error("SetArticlesReadBulk(both, true) marked an article outside the id list")
	}

	count, err = svc.SetArticlesReadBulk(ctx, []int64{firstID}, false)
	if err != nil {
		t.Fatalf("SetArticlesReadBulk(one, false): %v", err)
	}
	if count != 1 {
		t.Fatalf("SetArticlesReadBulk(one, false) affected %d articles, want 1", count)
	}
	state = loadArticleState(t, ctx, pool, firstID)
	if state.isRead {
		t.Error("SetArticlesReadBulk(one, false) left the article read")
	}
	if state.readAt != nil {
		t.Error("SetArticlesReadBulk(one, false) left read_at set")
	}
	if state := loadArticleState(t, ctx, pool, secondID); !state.isRead {
		t.Error("SetArticlesReadBulk(one, false) changed an article outside the id list")
	}
}
