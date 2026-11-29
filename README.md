# Edition

Edition is a fast, self-hosted, single-user RSS and Atom feed reader designed as an attention firewall. It groups coverage of the same story into neutral multi-source briefings, organizes your subscriptions into auto-discovered and prompt-defined topic streams, and learns what you want more or less of without hiding your chronological history.

Built as a single Go binary with an embedded React and TypeScript web app backed by PostgreSQL and `pgvector`, or by a single SQLite file.

![Edition desktop reading stream](docs/media/edition-desktop.png)

> **Promo video:** Watch [`docs/media/edition-promo.mp4`](docs/media/edition-promo.mp4) (script in [`docs/promo/script.md`](docs/promo/script.md)).

## What Edition does

- **Story clustering with neutral overviews:** Multiple posts covering the same news event collapse into one story card with a concise, neutral briefing, inline source links, a right-floated lead image, and nested 3-line source briefs underneath.
- **Auto-discovered and custom prompt-driven topics:** Edition discovers recurring themes across your feeds automatically and lets you define your own topic streams with a **name** and a **clustering prompt**. New custom topics immediately scan the last 14 days of posts in the background and classify incoming articles continuously.
- **Attention firewall with honest chronology:** Every stream defaults to ranked order, boosted by `+` and softly dimmed to a quiet 1-line strip by `-`. Dimmed items stay unread and remain visible (muted) whenever you switch any stream to chronological mode.
- **Readability hydration:** Short or truncated RSS items are automatically fetched and extracted with readability so opening any source defaults to clean, full-text prose (with a one-click toggle back to raw feed HTML).
- **Keyboard-first desktop, swipe-friendly mobile:** Smart-paging `j`/`k` navigation, `n`/`p` story jumping, `→`/`←` inline source expansion, `g t` quick switcher, and swipe-to-read / swipe-to-dim on phones.
- **Category-organized feed management:** Two-pane feed directory with category grouping, drag-and-drop recategorization, inline name/URL/category editing, an **Issues** view for failing feeds, and OPML 2.0 import and export.
- **FreshRSS migration:** Back-import years of feeds, categories, articles, read state, and saved favorites directly from a FreshRSS SQLite database.

## Screenshots

<table>
  <tr>
    <td width="68%">
      <img src="docs/media/edition-custom-topics.png" alt="Custom prompt-driven topics modal" />
      <br />
      <sub>Define custom topic streams with a name and natural-language clustering prompt.</sub>
    </td>
    <td width="32%">
      <img src="docs/media/edition-mobile.png" alt="Edition mobile view" />
      <br />
      <sub>Mobile reading sheet with underlined topic tabs and swipe triage.</sub>
    </td>
  </tr>
  <tr>
    <td colspan="2">
      <img src="docs/media/edition-manage-feeds.png" alt="Category-organized Manage Feeds directory" />
      <br />
      <sub>Two-pane category directory with drag-and-drop organization, inline URL editing, and broken-feed triage.</sub>
    </td>
  </tr>
</table>

## Architecture

Edition runs a database-backed job queue (`FOR UPDATE SKIP LOCKED` on PostgreSQL) inside the server process. Incoming articles flow through hydration, embedding, event clustering, neutral overview generation, topic classification, and affinity ranking:

```mermaid
flowchart LR
  Feeds["RSS / Atom / JSON Feeds"] --> Poller["Feed Poller"]
  Poller --> Hydrator["Readability Hydrator"]
  Hydrator --> Embedder["Embedder, emb-qwen3"]
  Embedder --> Story["Story Clusterer, link + vector + System One"]
  Story --> Overview["Neutral Overview LLM, deepseek-4.1-flash-background"]
  Embedder --> Topics["Topic Classifier, auto + custom prompts"]
  Story --> Ranker["Affinity Ranker & Soft Dimming"]
  Topics --> Ranker
  Ranker --> API["Go HTTP API & Embedded React SPA"]
```

- **Storage:** PostgreSQL 17 with `pgvector` (supports variable-dimension embeddings cleanly across 768, 1024, and 3584 dimensions), or SQLite. `DATABASE_URL` picks the backend: a `postgres://` URL uses PostgreSQL, and `sqlite:<path>` uses one SQLite file through the pure-Go `modernc.org/sqlite` driver, so the binary still needs no cgo. On SQLite, full-text search uses FTS5 and vector similarity is computed in Go over the clustering window instead of an HNSW index. For very large archives, PostgreSQL with HNSW indexes scales further.
- **AI pipeline:** Uses LunaRoute (`https://gw.lunaroute.com/v1`) for embeddings (`/v1/embeddings`), fast calibrated yes/no decisions (`/v1/systemone`, e.g., `djev` or `pplx-decider-v1.3`), and structured JSON generation (`/v1/responses`, e.g., `deepseek-4.1-flash-background`). All models are runtime-configurable through environment variables.

## Quick start (Docker Compose)

1. Copy the example configuration and set your API key:

   ```bash
   cp .env.example .env
   ```

   Edit `.env` and set `LUNAROUTE_API_KEY` (and optionally `EDITION_PASSWORD` or `EDITION_PASSWORD_HASH` if exposing Edition outside a private Tailscale network). Leave password variables blank to run without login on a private network.

2. Build and start PostgreSQL and Edition:

   ```bash
   docker compose up -d --build
   ```

   To run on SQLite with no Postgres container, use the SQLite compose file instead. The database lives in the `edition_data` volume as `/data/edition.db`:

   ```bash
   docker compose -f compose.sqlite.yaml up -d --build
   ```

3. Open `http://localhost:8080` (or `http://<your-host>:8080` over Tailscale). Check server health at:

   ```bash
   curl -s http://localhost:8080/api/health
   ```

## Configuration

See [`.env.example`](.env.example) for the complete list. Key environment variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://edition:edition@127.0.0.1:55432/edition?sslmode=disable` | PostgreSQL connection string, or `sqlite:<path>` (for example `sqlite:./edition.db`) for SQLite |
| `EDITION_ADDR` | `:8080` | HTTP listen address |
| `EDITION_PORT` | `8080` | Host port exposed by `compose.yaml` |
| `EDITION_PASSWORD` / `EDITION_PASSWORD_HASH` | *(empty)* | Optional single-user login password or bcrypt hash |
| `EDITION_SESSION_SECRET` | *(random per boot)* | Secret for signing session cookies |
| `LUNAROUTE_BASE_URL` | `https://gw.lunaroute.com/v1` | AI gateway base URL |
| `LUNAROUTE_API_KEY` | *(empty)* | API key (AI jobs pause cleanly when unset) |
| `EDITION_EMBED_MODEL` | `emb-qwen3` | Embedding model for vectors |
| `EDITION_DECIDER_MODEL` | `pplx-decider-v1.3` | Decision model (`djev`, `pplx-decider-v1.3`, or `clairic-flash`) |
| `EDITION_LLM_MODEL` | `deepseek-4.1-flash-background` | Full LLM for neutral overviews and topic naming |
| `EDITION_STORY_SIM_THRESHOLD` | `0.72` | Cosine similarity floor for story cluster candidates |
| `EDITION_STORY_DECIDE_THRESHOLD` | `0.70` | Decision probability floor to merge into a story cluster |
| `EDITION_TOPIC_DECIDE_THRESHOLD` | `0.65` | Decision probability floor for topic assignment |
| `EDITION_DIM_THRESHOLD` | `-0.35` | Affinity score threshold below which items soft-dim |

## CLI commands

Build the standalone binary with `make build`:

```bash
./edition serve
./edition import-freshrss --db /path/to/freshrss.sqlite --cluster-days 30
./edition recluster --days 30 [--topics-only] [--run-now]
./edition cluster-eval --out ./eval-report --days 7 --embed emb-qwen3 --deciders djev,pplx-decider-v1.3
```

- **`import-freshrss`**: Imports categories, feeds, articles, read state, and starred favorites from a FreshRSS SQLite database, then enqueues embedding and clustering jobs for recent entries.
- **`recluster`**: Re-runs story clustering and/or topic discovery across the specified lookback window.
- **`cluster-eval`**: Benchmarks embedding and decision model combinations against your real imported feeds and writes an HTML comparison report.

## Keyboard shortcuts

| Key | Action |
| --- | --- |
| `j` / `k` | Smart-page through tall cards, then advance or step back |
| `n` / `p` (`Shift+J` / `Shift+K`) | Jump story to story (marks skipped story read) |
| `→` / `←` | Open focused source or essay inline / collapse and step back |
| `o` / `Enter` | Toggle focused item or fold a cluster's sources list |
| `m` | Toggle read / unread |
| `s` | Toggle saved |
| `+` / `-` | Mark "Into this" or softly dim ("Not into this") |
| `v` | Open original article in a new tab |
| `r` | Toggle Ranked / Chronological order |
| `Shift+A` | Mark all unread in current stream as read |
| `g a` / `g s` | Jump to All Unread / Saved |
| `g t` | Open quick topic and feed switcher |
| `/` | Focus search |
| `?` | Show keyboard shortcuts |
| `Esc` | Cancel edit or close modal |

## Development

Requires Go 1.26+ and Node.js 22+. PostgreSQL 17 with `pgvector` is needed only for the PostgreSQL test run.

```bash
# Run backend tests against an isolated Postgres test database
EDITION_TEST_DATABASE_URL="postgres://edition:edition@127.0.0.1:55433/edition_test?sslmode=disable" go test -count=1 ./...

# Run the same backend tests on SQLite (no database server needed)
make test-sqlite

# Run the server on a local SQLite file
DATABASE_URL=sqlite:./edition.db ./edition serve

# Run frontend unit tests, typecheck, and production bundle
npm --prefix web test -- --run
npm --prefix web run typecheck
npm --prefix web run build

# Build standalone binary with embedded SPA
make build
```

## License

MIT
