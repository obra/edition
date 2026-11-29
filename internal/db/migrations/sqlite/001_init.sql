-- Edition initial schema for SQLite. It mirrors postgres/001_init.sql.
--
-- Type mapping:
--   BIGSERIAL     -> INTEGER PRIMARY KEY AUTOINCREMENT (ids are never reused)
--   TIMESTAMPTZ   -> TEXT 'YYYY-MM-DD HH:MM:SS.ffffff+00:00' in UTC, so text
--                    order is time order; the db package reads and writes it
--   BOOLEAN       -> 0/1
--   TEXT[]        -> JSON array text
--   JSONB         -> JSON text
--   vector        -> little-endian float32 BLOB; no ANN index, the
--                    cosine_distance() function scans in Go
--   search_tsv    -> the articles_fts FTS5 table, kept in sync by triggers

CREATE TABLE categories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT UNIQUE NOT NULL,
	freshrss_id INTEGER UNIQUE,
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
);

CREATE TABLE feeds (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL DEFAULT 'rss'
		CONSTRAINT feeds_kind_check CHECK (kind IN ('rss', 'atom', 'jsonfeed', 'social', 'whatsapp', 'manual')),
	url TEXT UNIQUE NOT NULL,
	title TEXT NOT NULL,
	site_url TEXT,
	description TEXT,
	category_id INTEGER REFERENCES categories(id) ON DELETE SET NULL,
	freshrss_id INTEGER UNIQUE,
	etag TEXT,
	last_modified TEXT,
	poll_interval_sec INTEGER NOT NULL DEFAULT 900,
	next_poll_at TEXT,
	last_polled_at TEXT,
	last_error TEXT,
	error_count INTEGER NOT NULL DEFAULT 0,
	paused BOOLEAN NOT NULL DEFAULT false
);

CREATE TABLE articles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	feed_id INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
	guid TEXT NOT NULL,
	url TEXT NOT NULL,
	canonical_url TEXT,
	linked_urls TEXT NOT NULL DEFAULT '[]',
	title TEXT NOT NULL,
	author TEXT,
	content_html TEXT,
	content_text TEXT,
	extracted_html TEXT,
	extracted_text TEXT,
	extraction_status TEXT NOT NULL DEFAULT 'none'
		CONSTRAINT articles_extraction_status_check CHECK (extraction_status IN ('none', 'ok', 'failed', 'skipped')),
	source_meta TEXT,
	published_at TEXT NOT NULL,
	fetched_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	is_read BOOLEAN NOT NULL DEFAULT false,
	read_at TEXT,
	is_saved BOOLEAN NOT NULL DEFAULT false,
	saved_at TEXT,
	state_updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	freshrss_id INTEGER,
	UNIQUE (feed_id, guid)
);

CREATE INDEX idx_articles_unread_published ON articles (is_read, published_at DESC);
CREATE INDEX idx_articles_unread_fetched ON articles (is_read, fetched_at DESC);
CREATE INDEX idx_articles_state_updated ON articles (state_updated_at DESC);
CREATE INDEX idx_articles_feed_unread_published ON articles (feed_id, is_read, published_at DESC);
CREATE INDEX idx_articles_saved ON articles (is_saved, saved_at DESC) WHERE is_saved = true;
CREATE INDEX idx_articles_canonical_url ON articles (canonical_url);

-- Full-text search over the same text Postgres indexes in search_tsv.
CREATE VIRTUAL TABLE articles_fts USING fts5(
	title, content_text, extracted_text,
	content = 'articles', content_rowid = 'id',
	tokenize = 'porter unicode61'
);

CREATE TRIGGER articles_fts_insert AFTER INSERT ON articles BEGIN
	INSERT INTO articles_fts (rowid, title, content_text, extracted_text)
	VALUES (new.id, new.title, coalesce(new.content_text, ''), coalesce(new.extracted_text, ''));
END;

CREATE TRIGGER articles_fts_delete AFTER DELETE ON articles BEGIN
	INSERT INTO articles_fts (articles_fts, rowid, title, content_text, extracted_text)
	VALUES ('delete', old.id, old.title, coalesce(old.content_text, ''), coalesce(old.extracted_text, ''));
END;

CREATE TRIGGER articles_fts_update AFTER UPDATE OF title, content_text, extracted_text ON articles BEGIN
	INSERT INTO articles_fts (articles_fts, rowid, title, content_text, extracted_text)
	VALUES ('delete', old.id, old.title, coalesce(old.content_text, ''), coalesce(old.extracted_text, ''));
	INSERT INTO articles_fts (rowid, title, content_text, extracted_text)
	VALUES (new.id, new.title, coalesce(new.content_text, ''), coalesce(new.extracted_text, ''));
END;

CREATE TABLE article_embeddings (
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	dims INTEGER NOT NULL,
	embedding BLOB NOT NULL,
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	PRIMARY KEY (article_id, model)
);

CREATE INDEX idx_article_embeddings_model_dims ON article_embeddings (model, dims);

CREATE TABLE story_clusters (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	headline TEXT NOT NULL,
	overview_md TEXT,
	overview_html TEXT,
	embedding_model TEXT,
	centroid_dims INTEGER,
	centroid BLOB,
	first_published_at TEXT NOT NULL,
	last_published_at TEXT NOT NULL,
	article_count INTEGER NOT NULL DEFAULT 0,
	distinct_feed_count INTEGER NOT NULL DEFAULT 0,
	overview_article_count INTEGER NOT NULL DEFAULT 0,
	overview_updated_at TEXT,
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
);

CREATE INDEX idx_story_clusters_last_published ON story_clusters (last_published_at DESC);

CREATE TABLE story_cluster_articles (
	cluster_id INTEGER NOT NULL REFERENCES story_clusters(id) ON DELETE CASCADE,
	article_id INTEGER UNIQUE NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	match_score REAL,
	added_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	PRIMARY KEY (cluster_id, article_id)
);

CREATE TABLE topics (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	slug TEXT UNIQUE NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	embedding_model TEXT,
	centroid_dims INTEGER,
	centroid BLOB,
	status TEXT NOT NULL DEFAULT 'active'
		CONSTRAINT topics_status_check CHECK (status IN ('active', 'archived')),
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
);

CREATE TABLE article_topics (
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	topic_id INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
	confidence REAL NOT NULL,
	assigned_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	PRIMARY KEY (article_id, topic_id)
);

CREATE INDEX idx_article_topics_topic ON article_topics (topic_id, article_id);

CREATE TABLE feedback (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	target_type TEXT NOT NULL
		CONSTRAINT feedback_target_type_check CHECK (target_type IN ('article', 'cluster', 'topic')),
	target_id INTEGER NOT NULL,
	value INTEGER NOT NULL CONSTRAINT feedback_value_check CHECK (value IN (-1, 1)),
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	UNIQUE (target_type, target_id)
);

CREATE TABLE article_scores (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	affinity_score REAL NOT NULL DEFAULT 0,
	is_dimmed BOOLEAN NOT NULL DEFAULT false,
	updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
);

CREATE TABLE jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL,
	dedupe_key TEXT UNIQUE,
	payload TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	attempts INTEGER NOT NULL DEFAULT 0,
	run_after TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now')),
	last_error TEXT,
	created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
);

CREATE INDEX idx_jobs_pending ON jobs (status, run_after, id);
