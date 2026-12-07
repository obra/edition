# Changelog

All notable user-facing changes to Edition are documented here. **Settings -> Releases** renders these release notes directly from this file, including offline.

## 2026-12-10: Social Links Mark-All-Read

### Fixed
- **Mark all as read on Social Links:** Clicking **Mark all as read** in the combined **Social Links** view now marks all qualifying social articles and social story clusters read cleanly (with Undo support) while leaving unrelated RSS feeds, Saved articles, muted authors, and unfollowed backlinks untouched.

## 2026-12-09: Native Feedback Integration, Social Link Feeds, and Unified Settings

### Added
- **One-step Feedback connection:** Paste any Feedback feed, OPML, or base URL with feed token under **Settings -> Social** to auto-discover X, Threads, and LinkedIn sources, toggle individual sources, keep per-source conditional polling watermarks, and preserve follow-graph and reply/mention semantics.
- **First-class per-platform social link feeds:** Outbound web links shared on X, Threads, LinkedIn, and Bluesky surface as dedicated feeds (`X Links`, `Threads Links`, `LinkedIn Links`, `Bluesky Links`) under the **Social Links** category in the sidebar, supporting unread counts, mark-all-as-read, and offline PWA sync.
- **JSON Feed social sources:** Connect standalone JSON Feed 1.1 social feeds under **Settings -> Social** with AES-GCM encrypted feed URL storage, redacted URL display, conditional `ETag`/`Last-Modified` polling, author follow toggles, repost/reply filters, and `LinkedIn` and `JSON Feed` labels in **Articles & social**.
- **Atom related link extraction and in-place entry updates:** Atom feeds now extract `<link rel="related">` URLs ahead of inline links and update existing articles in place when `<updated>` advances while preserving read and saved state.

### Changed
- **Unified Settings workspace:** Merged **Manage feeds** (`Feeds` and `Social`) into a single responsive **Settings** dialog (`Feeds`, `Social`, `Reading`, `Prompts`, `Capture`, `Account`, `Releases`) with one **Settings** button in the sidebar footer, a quick **+** add-feed shortcut beside **Feeds**, and a **Social settings** header button on social link feeds.

## 2026-12-07: Choose an AI provider per role

### Added
- **Choose an AI provider per role:** Embeddings, story and topic decisions, and briefing generation can each use LunaRoute or Ollama, local or hosted, through `EDITION_EMBED_PROVIDER`, `EDITION_DECIDER_PROVIDER`, and `EDITION_LLM_PROVIDER` (see `docs/ai-providers.md`). LunaRoute remains the default, and Ollama vectors are stored separately so switching back keeps your existing vectors.

## 2026-12-07: v2026.12.07 - Articles & Social, Shared Links, and Social Clustering

### Added
- **Versioned releases and CLI version command:** Added CalVer `v2026.12.07` builds for Linux and macOS (`amd64` and `arm64`), an `edition version` (`--version` / `-v`) CLI command, a `version` field on `/api/health`, and a release version badge inside **Settings -> Releases**.
- **Bluesky (ATProto) following links and social context:** Connect your Bluesky handle and an App Password under **Manage Feeds -> Social** (supporting both `bsky.social` and custom PDS hosts) to pull outbound links shared by people you follow, deduplicate them against RSS and Saved articles, boost multi-sharer stories in ranking, configure **Social scope**, and browse shared links in a dedicated **Social Links** view.
- **Unified collapsible Articles & social drawer beneath stories:** Stories show one collapsible **Articles & social** drawer (inspired by Nerdticker) directly below the action bar, combining member articles and social posts on one editorial timeline with followed and post counts, provenance verbs (`linked it`, `quoted it`, `discussing it`), an **Also passed along by** corroboration line for bare link shares, **Show all posts** expansion, reversible inline account muting with **Undo**, and a single **Collapse articles & social** option under **Settings -> Reading**.
- **Linkless social reaction clustering:** Substantive linkless Bluesky posts from people you follow are embedded and matched to related stories and topics using a customizable `social_story_match` prompt under **Settings -> Prompts**, appearing in the **Social** section with a `discussing it` label.
- **Provider-agnostic social ingestion API:** Added `POST /api/social/ingest` and provider-agnostic social tables so Mastodon, X, Threads, and other collectors can plug into the same **Articles & social** drawer and **Social Links** pipeline later.

## 2026-12-05: Release notes, Dark mode, and Passkey sign-in

### Added
- **Release notes in Settings:** Read Edition's changelog directly inside **Settings -> Releases**, bundled into the app so it works offline too.
- **Dark mode and Match-device mode:** Added a WCAG AA+ editorial dark palette, smoked Liquid Glass mobile chrome, zero-flash pre-paint boot, dynamic `<meta name="theme-color">` updates, and a **Theme** selector (`Match device`, `Light`, `Dark`) under **Settings -> Appearance**.

### Changed
- **Public site refresh:** Updated the Edition marketing site templates, bundled Inter typography, and refreshed live product captures.

### Fixed
- **Passkey sign-in on signed-out visits:** `GET /api/auth/status`, `/api/auth/logout`, and `/api/auth/logout-all` now report enrolled passkeys while signed out so **Sign in with Passkey** appears immediately on the login screen.

## 2026-12-01: First-run onboarding, Passkeys, Device Codes, and Tailscale HTTPS

### Added
- **First-run account onboarding:** Authentication is enabled by default (`EDITION_AUTH_DISABLED=true` opts out locally). New installs lock protected routes until an owner creates a username and password in the web UI, with persistent SQLite session signing secrets and `edition reset-password` CLI recovery.
- **WebAuthn passkeys:** Enroll Face ID, Touch ID, or password-manager passkeys right after any non-passkey login, sign in with one tap over HTTPS, and manage passkeys, passwords, or **Sign out everywhere** under **Settings -> Account**.
- **RFC 8628 device-code auth for API clients:** CLI tools and scripts can request a short code via `POST /api/auth/device/start`, send you to `/device?code=...` for browser approval, and receive a revocable Bearer API token without pasting passwords.
- **Per-IP rate limiting and privilege separation:** Added sliding-window rate limits on login, passkey, and device-code routes, and restricted account, token, and passkey management to browser sessions (`403` for Bearer tokens).
- **Tailscale HTTPS serving:** Added `EDITION_PUBLIC_URL` support so Edition runs cleanly behind `tailscale serve --https=443` with Secure Context WebAuthn origins and `Secure` session cookies.

### Changed
- **Offline cache hygiene:** Bumped the Service Worker API cache to `v3`, excluded `/api/settings/` and `/device` navigations from caching, and made logout unconditionally clear IndexedDB, Cache Storage, and in-flight syncs even when offline.

## 2026-11-30: Read-It-Later Queue, API Tokens, and Non-Destructive Unsubscribe

### Added
- **Read-It-Later capture queue:** Save any web URL directly into Edition from the inline **Save URL** bar, Quick Switcher, Apple Shortcuts, PWA Share Target, browser bookmarklet, or `POST /api/saved`, with full Readability HTML extraction, personal notes, refetch, and an unread-first **Saved** view.
- **Personal API tokens:** Create, copy once, and revoke `ed_...` Bearer tokens under **Settings -> Capture** alongside ready-to-copy iOS Shortcut and bookmarklet snippets.

### Changed
- **Instant non-destructive unsubscribe:** Unsubscribing soft-marks a feed (`unsubscribed_at`) instead of deleting historical posts, keeps old saved and read stories intact, excludes unsubscribed feeds from future Front Page editions, and shows clear confirmation loading states.

## 2026-11-29: Pure-Go SQLite Migration, Front Page Editions, and iPhone Duo Polish

### Added
- **Front Page dated editions:** Replaced the horizontal topic bar with a dated Front Page briefing summarizing each topic cluster, paired with on-demand **Previous Coverage** timelines showing related earlier stories.
- **Editable AI prompts:** View, customize, and reset story overview, Front Page edition, and topic clustering prompts under **Settings -> Prompts**.
- **Mobile Liquid Glass and iPhone Duo cover-screen UX:** Added a beveled right/left cover-screen gutter dock, 44px touch targets, swipe-to-save and swipe-to-read trays, scroll auto-mark-read, compact 3-story density, and **Settings -> Reading** controls (including desktop/tablet compact view and configurable collapsed sources).
- **Automatic infinite scroll and full-stream Mark all as read:** Streams load the next page automatically as you scroll, and **Mark all as read** lets you clear either visible items or the entire feed/topic.

### Changed
- **Pure-Go SQLite single-container architecture:** Migrated Edition off PostgreSQL 17 and `pgvector` to a single pure-Go SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) container with WAL mode, FTS5 search, an in-memory int8 vector index with float32 rerank, and a `cmd/pg2sqlite` migration tool.
- **Topic streams default to Unread:** Opening a topic cluster now defaults to unread stories instead of showing all stories.

## 2026-11-28: Custom Prompt Topics, Offline-First PWA, and Mobile Redesign

### Added
- **Custom prompt-driven topic clusters:** Define your own topics with a name and natural-language prompt, and preview matching stories before saving.
- **Local-first offline PWA:** Added incremental `/api/sync` delta syncing, an IndexedDB local corpus and query engine, a background Web Worker sync coordinator, offline mutation queueing, and installable PWA icons and manifest.
- **iPhone Duo Safari and mobile/iPadOS layout:** Added safe-area support, hinge-aware two-pane fold/unfold behavior, native swipe action trays, and a condensed two-pane category workspace for **Manage Feeds** with URL editing and OPML import/export.
- **Project documentation and media:** Added MIT license, README, screenshots, and a 1080p promotional video.

### Changed
- **Story-first editorial reading:** Unified visual design with Newsreader and Inter typography, story-first cluster overviews, flush expandable sub-articles with readable text by default, preview thumbnails, keyboard navigation (`j`/`k`, arrows, `?`, `Cmd/Ctrl+K`), and desaturated styling for read stories.

## 2026-11-27: Initial Edition Architecture

### Added
- **Design and core architecture:** Specified Edition as a single-user editorial feed reader combining RSS/Atom ingestion, FreshRSS archive import, LunaRoute embeddings and decision models, automatic story clustering, topic ranking with per-story/per-topic thumbs-up and dimming feedback, and keyboard-first reading.
