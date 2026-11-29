// Command edition runs the Edition feed reader server and its maintenance
// subcommands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/obra/edition/internal/app"
	"github.com/obra/edition/internal/clustering"
	"github.com/obra/edition/internal/config"
	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/importer"
	"github.com/obra/edition/internal/jobs"
	"github.com/obra/edition/internal/lunaroute"
)

// main runs the CLI and exits with its status code.
func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

// runCLI dispatches one Edition subcommand and returns its exit code: 0 on
// success, 1 on a runtime error, and 2 on a usage error.
func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "serve":
		return runServe(args[1:], stderr)
	case "import-freshrss":
		return runImportFreshRSS(args[1:], stdout, stderr)
	case "cluster-eval":
		return runClusterEval(args[1:], stdout, stderr)
	case "recluster":
		return runRecluster(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "edition: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

// printUsage writes the top-level command help.
func printUsage(w io.Writer) {
	fmt.Fprint(w, `Edition is a personal feed reader with AI-assisted triage.

Usage:
  edition serve
  edition import-freshrss --db <snapshot.sqlite> [--cluster-days 30] [--batch-size 2000]
  edition cluster-eval --out <dir> [--days 7] [--embed models] [--deciders models]
                       [--llm model] [--max-articles 0]
  edition recluster [--days 30] [--topics-only] [--run-now]
  edition help

Run "edition <command> --help" for command flags.
`)
}

// parseFlags parses args into fs. It reports the exit code to use and whether
// parsing succeeded; help requests return (0, false).
func parseFlags(fs *flag.FlagSet, args []string, stderr io.Writer) (int, bool) {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	return 0, true
}

// openDatabase opens the configured database and applies migrations.
func openDatabase(ctx context.Context, cfg config.Config) (db.DB, error) {
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return pool, nil
}

// runServe runs the HTTP server until SIGINT or SIGTERM.
func runServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "edition serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "edition serve: load config: %v\n", err)
		return 1
	}

	application, err := app.New(context.Background(), cfg)
	if err != nil {
		fmt.Fprintf(stderr, "edition serve: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := application.RunServer(ctx); err != nil {
		fmt.Fprintf(stderr, "edition serve: %v\n", err)
		return 1
	}
	return 0
}

// importStats is the machine-readable import summary printed as the first
// stdout line.
type importStats struct {
	Categories      int `json:"categories"`
	Feeds           int `json:"feeds"`
	EntriesRead     int `json:"entries_read"`
	EntriesInserted int `json:"entries_inserted"`
	JobsEnqueued    int `json:"jobs_enqueued"`
}

// runImportFreshRSS imports a FreshRSS SQLite snapshot into Edition's database.
func runImportFreshRSS(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("import-freshrss", flag.ContinueOnError)
	dbPath := fs.String("db", "", "path to the FreshRSS SQLite database (required)")
	clusterDays := fs.Int("cluster-days", 30, "days of imported entries to enqueue background jobs for")
	batchSize := fs.Int("batch-size", 2000, "entries inserted per transaction")
	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "edition import-freshrss: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *dbPath == "" {
		fmt.Fprintln(stderr, "edition import-freshrss: --db is required")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "edition import-freshrss: load config: %v\n", err)
		return 1
	}

	ctx := context.Background()
	pool, err := openDatabase(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "edition import-freshrss: %v\n", err)
		return 1
	}
	defer pool.Close()

	stats, err := importer.ImportFreshRSS(ctx, pool, jobs.NewQueue(pool), importer.FreshRSSOptions{
		DBPath:      *dbPath,
		ClusterDays: *clusterDays,
		BatchSize:   *batchSize,
	})
	if err != nil {
		fmt.Fprintf(stderr, "edition import-freshrss: %v\n", err)
		return 1
	}

	summary := importStats{
		Categories:      stats.Categories,
		Feeds:           stats.Feeds,
		EntriesRead:     stats.EntriesRead,
		EntriesInserted: stats.EntriesInserted,
		JobsEnqueued:    stats.JobsEnqueued,
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		fmt.Fprintf(stderr, "edition import-freshrss: encode stats: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, string(encoded))
	fmt.Fprintf(stdout,
		"Imported %d categories, %d feeds, %d entries (%d new), enqueued %d jobs.\n",
		stats.Categories, stats.Feeds, stats.EntriesRead, stats.EntriesInserted, stats.JobsEnqueued)
	return 0
}

// runClusterEval compares clustering models and writes Markdown and HTML
// reports.
func runClusterEval(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "edition cluster-eval: load config: %v\n", err)
		return 1
	}

	fs := flag.NewFlagSet("cluster-eval", flag.ContinueOnError)
	days := fs.Int("days", 7, "article window in days")
	embedModels := fs.String("embed", cfg.EmbedModel, "comma-separated embedding models")
	deciderModels := fs.String("deciders", cfg.DeciderModel, "comma-separated decision models")
	outDir := fs.String("out", "", "report output directory (required)")
	maxArticles := fs.Int("max-articles", 0, "maximum articles to evaluate (0 means all)")
	llmModel := fs.String("llm", cfg.LLMModel, "language model used for overview samples")
	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "edition cluster-eval: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *outDir == "" {
		fmt.Fprintln(stderr, "edition cluster-eval: --out is required")
		return 2
	}
	if strings.TrimSpace(cfg.LunaRouteAPIKey) == "" {
		fmt.Fprintln(stderr, "edition cluster-eval: LUNAROUTE_API_KEY is required")
		return 1
	}

	ctx := context.Background()
	pool, err := openDatabase(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "edition cluster-eval: %v\n", err)
		return 1
	}
	defer pool.Close()

	client := lunaroute.NewClient(cfg.LunaRouteBaseURL, cfg.LunaRouteAPIKey, nil)
	summary, err := clustering.RunClusterEval(ctx, pool, client, client, client, clustering.EvalOptions{
		Days:          *days,
		EmbedModels:   splitCSV(*embedModels),
		DeciderModels: splitCSV(*deciderModels),
		LLMModel:      *llmModel,
		OutDir:        *outDir,
		MaxArticles:   *maxArticles,
	})
	if err != nil {
		fmt.Fprintf(stderr, "edition cluster-eval: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Evaluated %d articles across %d runs.\n", summary.ArticleCount, len(summary.Runs))
	for _, run := range summary.Runs {
		fmt.Fprintf(stdout,
			"- embed=%s decider=%s clusters=%d largest=%d embed_calls=%d embed_ms=%d decide_calls=%d decide_ms=%d clustering_ms=%d\n",
			run.EmbedModel, run.DeciderModel, run.ClusterCount, run.LargestCluster,
			run.EmbedCalls, run.EmbeddingMs, run.DecideCalls, run.DecideLatencyMs, run.ClusteringMs)
	}
	agreementKeys := make([]string, 0, len(summary.PairwiseAgreement))
	for key := range summary.PairwiseAgreement {
		agreementKeys = append(agreementKeys, key)
	}
	sort.Strings(agreementKeys)
	for _, key := range agreementKeys {
		fmt.Fprintf(stdout, "- agreement %s: %.2f\n", key, summary.PairwiseAgreement[key])
	}
	fmt.Fprintf(stdout, "report: %s\n", summary.ReportMDPath)
	fmt.Fprintf(stdout, "html report: %s\n", summary.ReportHTMLPath)
	return 0
}

// runRecluster enqueues a full or topic-only reclustering pass over recent
// articles.
func runRecluster(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("recluster", flag.ContinueOnError)
	days := fs.Int("days", 30, "article window in days")
	topicsOnly := fs.Bool("topics-only", false, "only rediscover topics and refresh ranking")
	runNow := fs.Bool("run-now", false, "drain the queue before exiting")
	if code, ok := parseFlags(fs, args, stderr); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "edition recluster: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *days <= 0 {
		fmt.Fprintln(stderr, "edition recluster: --days must be positive")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "edition recluster: load config: %v\n", err)
		return 1
	}

	ctx := context.Background()
	pool, err := openDatabase(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "edition recluster: %v\n", err)
		return 1
	}
	defer pool.Close()

	queue := jobs.NewQueue(pool)
	embedCount, clusterCount := 0, 0

	if !*topicsOnly {
		rows, err := pool.Query(ctx, `
			SELECT a.id,
			       EXISTS (
			           SELECT 1 FROM article_embeddings e
			           WHERE e.article_id = a.id AND e.model = $2
			       )
			FROM articles a
			WHERE a.published_at >= `+reclusterCutoff(pool.Dialect(), "$1")+`
			ORDER BY a.id`, *days, cfg.EmbedModel)
		if err != nil {
			fmt.Fprintf(stderr, "edition recluster: query recent articles: %v\n", err)
			return 1
		}

		type reclusterArticle struct {
			id       int64
			embedded bool
		}
		articles := make([]reclusterArticle, 0)
		for rows.Next() {
			var article reclusterArticle
			if err := rows.Scan(&article.id, &article.embedded); err != nil {
				rows.Close()
				fmt.Fprintf(stderr, "edition recluster: scan recent article: %v\n", err)
				return 1
			}
			articles = append(articles, article)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			fmt.Fprintf(stderr, "edition recluster: iterate recent articles: %v\n", err)
			return 1
		}
		rows.Close()

		// Enqueue only after the read cursor is closed, so a slow insert never
		// holds the article scan open.
		for _, article := range articles {
			payload := map[string]int64{"article_id": article.id}
			kind := jobs.KindEmbed
			if article.embedded {
				kind = jobs.KindStoryCluster
				clusterCount++
			} else {
				embedCount++
			}
			if err := queue.Enqueue(ctx, kind, "", payload); err != nil {
				fmt.Fprintf(stderr, "edition recluster: enqueue %s for article %d: %v\n", kind, article.id, err)
				return 1
			}
			if article.embedded {
				if err := queue.Enqueue(ctx, jobs.KindTopicAssign, "", payload); err != nil {
					fmt.Fprintf(stderr, "edition recluster: enqueue topic_assign for article %d: %v\n", article.id, err)
					return 1
				}
			}
		}
	}

	if err := queue.Enqueue(ctx, jobs.KindTopicDiscover, "", map[string]int{"lookback_days": *days}); err != nil {
		fmt.Fprintf(stderr, "edition recluster: enqueue topic discovery: %v\n", err)
		return 1
	}
	if err := queue.Enqueue(ctx, jobs.KindRankRefresh, "", struct{}{}); err != nil {
		fmt.Fprintf(stderr, "edition recluster: enqueue rank refresh: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Enqueued %d embed jobs, %d story cluster jobs, 1 topic discovery job, and 1 rank refresh.\n",
		embedCount, clusterCount)

	if *runNow {
		application, err := app.New(ctx, cfg, app.WithPool(pool))
		if err != nil {
			fmt.Fprintf(stderr, "edition recluster: %v\n", err)
			return 1
		}
		const drainCap = 100000
		ran := 0
		more := true
		for more && ran < drainCap {
			more, err = application.Queue.RunOnce(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "edition recluster: run queue: %v\n", err)
				return 1
			}
			if more {
				ran++
			}
		}
		if more {
			slog.Warn("recluster: --run-now drain cap reached with jobs still pending", "cap", drainCap)
		}
		fmt.Fprintf(stdout, "Ran %d jobs.\n", ran)
	}

	return 0
}

// splitCSV splits a comma-separated flag value, trimming whitespace and
// dropping empty entries.
func splitCSV(value string) []string {
	parts := strings.Split(value, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			values = append(values, trimmed)
		}
	}
	return values
}

// reclusterCutoff returns the timestamp expression for daysParam days before
// now. Postgres keeps its calendar-day interval arithmetic.
func reclusterCutoff(d db.Dialect, daysParam string) string {
	if d == db.SQLite {
		return d.AddSeconds("now()", "-86400 * "+daysParam)
	}
	return "now() - (" + daysParam + "::int * interval '1 day')"
}
