// Package app wires Edition's feeds, clustering, ranking, service, and HTTP
// layers into one runnable application.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/obra/edition/internal/api"
	"github.com/obra/edition/internal/clustering"
	"github.com/obra/edition/internal/config"
	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/feeds"
	"github.com/obra/edition/internal/jobs"
	"github.com/obra/edition/internal/lunaroute"
	"github.com/obra/edition/internal/model"
	"github.com/obra/edition/internal/ranking"
	"github.com/obra/edition/internal/service"
	"github.com/obra/edition/web"
)

const (
	// queueWorkers is how many background job workers RunServer starts.
	queueWorkers = 4
	// topicDiscoveryInterval is how often the server rediscovers topics.
	topicDiscoveryInterval = 24 * time.Hour
	// initialTopicDiscoveryArticles is the minimum number of embedded articles
	// before startup topic discovery runs.
	initialTopicDiscoveryArticles = 20
	// defaultTopicLookbackDays matches the pipeline's default discovery window.
	defaultTopicLookbackDays = 30
	// shutdownTimeout bounds graceful HTTP shutdown.
	shutdownTimeout = 10 * time.Second
	// feedHTTPTimeout bounds each outbound feed or article request.
	feedHTTPTimeout = 30 * time.Second
)

// App holds every wired subsystem of an Edition server.
type App struct {
	Cfg          config.Config
	Pool         db.DB
	Queue        *jobs.Queue
	Poller       *feeds.Poller
	Hydrator     *feeds.Hydrator
	Discoverer   *feeds.Discoverer
	OPML         *feeds.OPMLService
	LunaRoute    *lunaroute.Client
	Embedder     *clustering.ArticleEmbedder
	Clusterer    *clustering.StoryClusterer
	Overviewer   *clustering.OverviewGenerator
	Topics       *clustering.TopicManager
	Ranker       *ranking.Ranker
	Stream       *service.StreamService
	Mutations    *service.MutationService
	Feeds        *service.FeedService
	TopicService *service.TopicService
	Auth         *api.AuthManager
	Handler      http.Handler

	ownsPool bool
	aiReady  bool
}

// options collects the overrides New accepts.
type options struct {
	pool       db.DB
	httpClient *http.Client
	embedder   model.Embedder
	decider    model.Decider
	llm        model.TextGenerator
	baseURL    string
}

// Option overrides one dependency of New, primarily for tests.
type Option func(*options)

// WithPool makes the app use pool instead of opening one from the
// configuration. The caller keeps ownership of the pool.
func WithPool(pool db.DB) Option {
	return func(o *options) { o.pool = pool }
}

// WithHTTPClient makes the app use client for feed fetching and LunaRoute.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) { o.httpClient = client }
}

// WithLunaRouteClients replaces the LunaRoute-backed AI clients. Any nil
// client falls back to the LunaRoute client.
func WithLunaRouteClients(embedder model.Embedder, decider model.Decider, llm model.TextGenerator) Option {
	return func(o *options) {
		o.embedder = embedder
		o.decider = decider
		o.llm = llm
	}
}

// WithLunaRouteBaseURL overrides the configured LunaRoute base URL.
func WithLunaRouteBaseURL(baseURL string) Option {
	return func(o *options) { o.baseURL = baseURL }
}

// New opens the database unless a pool is supplied, applies migrations, wires
// every subsystem, and registers the background job handlers.
func New(ctx context.Context, cfg config.Config, opts ...Option) (*App, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	pool := o.pool
	ownsPool := false
	if pool == nil {
		var err error
		pool, err = db.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("app: open database: %w", err)
		}
		ownsPool = true
	}
	if err := db.Migrate(ctx, pool); err != nil {
		if ownsPool {
			pool.Close()
		}
		return nil, fmt.Errorf("app: migrate database: %w", err)
	}

	httpClient := o.httpClient
	if httpClient == nil {
		httpClient = feeds.NewSafeHTTPClient(feedHTTPTimeout, cfg.AllowPrivateFeeds)
	}

	baseURL := o.baseURL
	if baseURL == "" {
		baseURL = cfg.LunaRouteBaseURL
	}
	lunarouteClient := lunaroute.NewClient(baseURL, cfg.LunaRouteAPIKey, o.httpClient)

	embedder := o.embedder
	if embedder == nil {
		embedder = lunarouteClient
	}
	decider := o.decider
	if decider == nil {
		decider = lunarouteClient
	}
	llm := o.llm
	if llm == nil {
		llm = lunarouteClient
	}

	queue := jobs.NewQueue(pool)
	poller := feeds.NewPoller(pool, httpClient, queue, cfg.PollerWorkers)
	hydrator := feeds.NewHydrator(pool, httpClient)
	discoverer := feeds.NewDiscoverer(httpClient)
	opml := feeds.NewOPMLService(pool)

	articleEmbedder := clustering.NewArticleEmbedder(pool, embedder, queue, cfg.EmbedModel)
	clusterer := clustering.NewStoryClusterer(pool, decider, queue, clustering.StoryConfig{
		EmbedModel:      cfg.EmbedModel,
		DeciderModel:    cfg.DeciderModel,
		SimThreshold:    cfg.StorySimThreshold,
		DecideThreshold: cfg.StoryDecideThreshold,
	})
	sanitizeHTML := func(raw string) string {
		clean, _ := feeds.SanitizeHTML(raw)
		return clean
	}
	overviewer := clustering.NewOverviewGenerator(pool, llm, cfg.LLMModel, sanitizeHTML)
	topics := clustering.NewTopicManager(pool, decider, llm, clustering.TopicConfig{
		EmbedModel:      cfg.EmbedModel,
		DeciderModel:    cfg.DeciderModel,
		LLMModel:        cfg.LLMModel,
		DecideThreshold: cfg.TopicDecideThreshold,
	}).WithEmbedder(embedder)
	ranker := ranking.NewRanker(pool, cfg.EmbedModel, cfg.DimThreshold)

	aiReady := cfg.LunaRouteAPIKey != "" || (o.embedder != nil && o.decider != nil && o.llm != nil)
	stream := service.NewStreamService(pool)
	mutations := service.NewMutationService(pool, ranker)
	feedService := service.NewFeedService(pool, discoverer, poller, opml)
	topicService := service.NewTopicService(pool, queue)
	if aiReady {
		topicService = topicService.WithPreviewer(topics)
	}

	auth, err := api.NewAuthManager(cfg.Password, cfg.PasswordHash, cfg.SessionSecret)
	if err != nil {
		if ownsPool {
			pool.Close()
		}
		return nil, fmt.Errorf("app: configure auth: %w", err)
	}

	spaFS, err := web.DistFS()
	if err != nil {
		if ownsPool {
			pool.Close()
		}
		return nil, fmt.Errorf("app: load web assets: %w", err)
	}

	handler := api.NewRouter(api.RouterDeps{
		Auth:      auth,
		Stream:    stream,
		Mutations: mutations,
		Feeds:     feedService,
		Topics:    topicService,
		SPAFS:     spaFS,
	})

	application := &App{
		Cfg:          cfg,
		Pool:         pool,
		Queue:        queue,
		Poller:       poller,
		Hydrator:     hydrator,
		Discoverer:   discoverer,
		OPML:         opml,
		LunaRoute:    lunarouteClient,
		Embedder:     articleEmbedder,
		Clusterer:    clusterer,
		Overviewer:   overviewer,
		Topics:       topics,
		Ranker:       ranker,
		Stream:       stream,
		Mutations:    mutations,
		Feeds:        feedService,
		TopicService: topicService,
		Auth:         auth,
		Handler:      handler,
		ownsPool:     ownsPool,
		aiReady:      aiReady,
	}
	application.registerHandlers()

	if !auth.Enabled() {
		slog.Info("authentication disabled: set EDITION_PASSWORD or EDITION_PASSWORD_HASH to require login")
	}
	return application, nil
}

// articlePayload is the job payload shared by article-scoped handlers.
type articlePayload struct {
	ArticleID int64 `json:"article_id"`
}

// clusterPayload is the job payload for cluster-scoped handlers.
type clusterPayload struct {
	ClusterID int64 `json:"cluster_id"`
}

// topicDiscoverPayload is the job payload for topic discovery.
type topicDiscoverPayload struct {
	LookbackDays int `json:"lookback_days"`
}

// topicBackfillPayload is the job payload for custom topic backfill.
type topicBackfillPayload struct {
	TopicID      int64 `json:"topic_id"`
	LookbackDays int   `json:"lookback_days"`
}

// registerHandlers installs every background pipeline handler on the queue.
func (a *App) registerHandlers() {
	a.Queue.Register(jobs.KindHydrate, func(ctx context.Context, payload []byte) error {
		var p articlePayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if err := a.Hydrator.HydrateArticle(ctx, p.ArticleID); err != nil {
			return fmt.Errorf("hydrate article %d: %w", p.ArticleID, err)
		}
		if !a.aiReady {
			return nil
		}
		if err := a.Queue.Enqueue(ctx, jobs.KindEmbed, fmt.Sprintf("embed:%d", p.ArticleID), p); err != nil {
			return fmt.Errorf("enqueue embed for article %d: %w", p.ArticleID, err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindEmbed, func(ctx context.Context, payload []byte) error {
		var p articlePayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if err := a.Embedder.EmbedArticle(ctx, p.ArticleID); err != nil {
			return fmt.Errorf("embed article %d: %w", p.ArticleID, err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindStoryCluster, func(ctx context.Context, payload []byte) error {
		var p articlePayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if _, err := a.Clusterer.ClusterArticle(ctx, p.ArticleID); err != nil {
			return fmt.Errorf("cluster article %d: %w", p.ArticleID, err)
		}
		if err := a.Queue.Enqueue(ctx, jobs.KindRankRefresh, rankRefreshDedupeKey(time.Now()), struct{}{}); err != nil {
			return fmt.Errorf("enqueue rank refresh after article %d: %w", p.ArticleID, err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindClusterOverview, func(ctx context.Context, payload []byte) error {
		var p clusterPayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if err := a.Overviewer.GenerateOverview(ctx, p.ClusterID); err != nil {
			return fmt.Errorf("generate overview for cluster %d: %w", p.ClusterID, err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindTopicAssign, func(ctx context.Context, payload []byte) error {
		var p articlePayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if err := a.Topics.AssignArticleTopics(ctx, p.ArticleID); err != nil {
			return fmt.Errorf("assign topics to article %d: %w", p.ArticleID, err)
		}
		if err := a.Queue.Enqueue(ctx, jobs.KindRankRefresh, rankRefreshDedupeKey(time.Now()), struct{}{}); err != nil {
			return fmt.Errorf("enqueue rank refresh after article %d: %w", p.ArticleID, err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindTopicDiscover, func(ctx context.Context, payload []byte) error {
		var p topicDiscoverPayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		lookbackDays := p.LookbackDays
		if lookbackDays <= 0 {
			lookbackDays = defaultTopicLookbackDays
		}
		if err := a.Topics.DiscoverTopics(ctx, lookbackDays); err != nil {
			return fmt.Errorf("discover topics: %w", err)
		}
		if err := a.Queue.Enqueue(ctx, jobs.KindRankRefresh, rankRefreshDedupeKey(time.Now()), struct{}{}); err != nil {
			return fmt.Errorf("enqueue rank refresh after topic discovery: %w", err)
		}
		return nil
	})

	a.registerAIHandler(jobs.KindTopicBackfill, func(ctx context.Context, payload []byte) error {
		var p topicBackfillPayload
		if err := decodeJobPayload(payload, &p); err != nil {
			return err
		}
		if p.TopicID <= 0 {
			return fmt.Errorf("topic backfill: missing topic_id")
		}
		if _, err := a.Topics.BackfillTopic(ctx, p.TopicID, p.LookbackDays); err != nil {
			return fmt.Errorf("backfill topic %d: %w", p.TopicID, err)
		}
		if err := a.Queue.Enqueue(ctx, jobs.KindRankRefresh, rankRefreshDedupeKey(time.Now()), struct{}{}); err != nil {
			return fmt.Errorf("enqueue rank refresh after topic %d backfill: %w", p.TopicID, err)
		}
		return nil
	})

	a.Queue.Register(jobs.KindRankRefresh, func(ctx context.Context, _ []byte) error {
		if err := a.Ranker.RecomputeRecent(ctx); err != nil {
			return fmt.Errorf("recompute ranking: %w", err)
		}
		return nil
	})
}

// registerAIHandler installs an AI-backed handler that no-ops when the app has
// no LunaRoute credentials. Jobs left over from an import or from a server
// that previously had a key then finish cleanly instead of dead-lettering.
func (a *App) registerAIHandler(kind string, fn func(ctx context.Context, payload []byte) error) {
	a.Queue.Register(kind, func(ctx context.Context, payload []byte) error {
		if !a.aiReady {
			return nil
		}
		return fn(ctx, payload)
	})
}

// rankRefreshDedupeKey buckets background rank_refresh jobs into 30-second
// windows so bursty clustering/topic batches do not queue hundreds of duplicate
// full-window recomputations.
func rankRefreshDedupeKey(now time.Time) string {
	return fmt.Sprintf("rank_refresh:%d", now.UTC().Unix()/30)
}

// decodeJobPayload decodes one JSON job payload into dst.
func decodeJobPayload(payload []byte, dst any) error {
	if err := json.Unmarshal(payload, dst); err != nil {
		return fmt.Errorf("decode job payload: %w", err)
	}
	return nil
}

// RunServer starts the feed poller, job workers, periodic topic discovery when
// AI is configured, and the HTTP server. It returns when ctx is canceled or
// the server stops with an error, after a graceful shutdown.
func (a *App) RunServer(ctx context.Context) error {
	if a.ownsPool {
		defer a.Pool.Close()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := a.Poller.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("feed poller stopped", "error", err)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := a.Queue.Run(ctx, queueWorkers); err != nil {
			slog.Error("job queue stopped", "error", err)
		}
	}()

	if !a.aiReady {
		slog.Warn("AI jobs are disabled: set LUNAROUTE_API_KEY to run embedding, clustering, and topic jobs")
	}

	if a.aiReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.runTopicDiscovery(ctx)
		}()
	}

	server := &http.Server{
		Addr:              a.Cfg.Addr,
		Handler:           a.Handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
	case err := <-serverErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel()
			wg.Wait()
			return fmt.Errorf("app: serve HTTP: %w", err)
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()
	shutdownErr := server.Shutdown(shutdownCtx)

	cancel()
	wg.Wait()

	if shutdownErr != nil {
		return fmt.Errorf("app: shut down HTTP server: %w", shutdownErr)
	}
	return nil
}

// runTopicDiscovery performs the startup discovery gate and then asks for a
// fresh discovery every topicDiscoveryInterval.
func (a *App) runTopicDiscovery(ctx context.Context) {
	a.maybeDiscoverInitialTopics(ctx)

	ticker := time.NewTicker(topicDiscoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.enqueueTopicDiscovery(ctx, ""); err != nil && ctx.Err() == nil {
				slog.Error("enqueue periodic topic discovery", "error", err)
			}
		}
	}
}

// maybeDiscoverInitialTopics enqueues discovery at startup when no topic is
// active yet and enough articles are embedded to make clustering meaningful.
func (a *App) maybeDiscoverInitialTopics(ctx context.Context) {
	var activeTopics, embeddedArticles int
	err := a.Pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM topics WHERE status = 'active'),
			(SELECT count(*) FROM article_embeddings)`).Scan(&activeTopics, &embeddedArticles)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("check initial topic discovery", "error", err)
		}
		return
	}
	if activeTopics != 0 || embeddedArticles < initialTopicDiscoveryArticles {
		return
	}
	if err := a.enqueueTopicDiscovery(ctx, ""); err != nil && ctx.Err() == nil {
		slog.Error("enqueue initial topic discovery", "error", err)
	}
}

// enqueueTopicDiscovery queues one topic discovery job for the configured
// window.
func (a *App) enqueueTopicDiscovery(ctx context.Context, dedupeKey string) error {
	lookbackDays := a.Cfg.ClusterWindowDays
	if lookbackDays <= 0 {
		lookbackDays = defaultTopicLookbackDays
	}
	return a.Queue.Enqueue(ctx, jobs.KindTopicDiscover, dedupeKey,
		topicDiscoverPayload{LookbackDays: lookbackDays})
}
