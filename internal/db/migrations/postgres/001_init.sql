-- Edition initial schema (Postgres 17 + pgvector).
--
-- Migrate runs this file inside a transaction. Unqualified objects live in
-- the connection's current schema, so test pools keep their tables in an
-- isolated test_<hex> schema. The vector extension itself is installed in
-- public and reached through the search_path, so every test schema shares it.

CREATE EXTENSION IF NOT EXISTS vector SCHEMA public;

CREATE TABLE categories (
	id BIGSERIAL PRIMARY KEY,
	name TEXT UNIQUE NOT NULL,
	freshrss_id BIGINT UNIQUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE feeds (
	id BIGSERIAL PRIMARY KEY,
	kind TEXT NOT NULL DEFAULT 'rss'
		CONSTRAINT feeds_kind_check CHECK (kind IN ('rss', 'atom', 'jsonfeed', 'social', 'whatsapp', 'manual')),
	url TEXT UNIQUE NOT NULL,
	title TEXT NOT NULL,
	site_url TEXT,
	description TEXT,
	category_id BIGINT REFERENCES categories(id) ON DELETE SET NULL,
	freshrss_id BIGINT UNIQUE,
	etag TEXT,
	last_modified TEXT,
	poll_interval_sec INT NOT NULL DEFAULT 900,
	next_poll_at TIMESTAMPTZ,
	last_polled_at TIMESTAMPTZ,
	last_error TEXT,
	error_count INT NOT NULL DEFAULT 0,
	paused BOOLEAN NOT NULL DEFAULT false
);

CREATE TABLE articles (
	id BIGSERIAL PRIMARY KEY,
	feed_id BIGINT NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
	guid TEXT NOT NULL,
	url TEXT NOT NULL,
	canonical_url TEXT,
	linked_urls TEXT[] NOT NULL DEFAULT '{}',
	title TEXT NOT NULL,
	author TEXT,
	content_html TEXT,
	content_text TEXT,
	extracted_html TEXT,
	extracted_text TEXT,
	extraction_status TEXT NOT NULL DEFAULT 'none'
		CONSTRAINT articles_extraction_status_check CHECK (extraction_status IN ('none', 'ok', 'failed', 'skipped')),
	source_meta JSONB,
	published_at TIMESTAMPTZ NOT NULL,
	fetched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	is_read BOOLEAN NOT NULL DEFAULT false,
	read_at TIMESTAMPTZ,
	is_saved BOOLEAN NOT NULL DEFAULT false,
	saved_at TIMESTAMPTZ,
	state_updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	freshrss_id BIGINT,
	search_tsv TSVECTOR GENERATED ALWAYS AS (
		to_tsvector(
			'english',
			coalesce(title, '') || ' ' || coalesce(content_text, '') || ' ' || coalesce(extracted_text, '')
		)
	) STORED,
	UNIQUE (feed_id, guid)
);

CREATE INDEX idx_articles_unread_published ON articles (is_read, published_at DESC);
CREATE INDEX idx_articles_unread_fetched ON articles (is_read, fetched_at DESC);
CREATE INDEX idx_articles_state_updated ON articles (state_updated_at DESC);
CREATE INDEX idx_articles_feed_unread_published ON articles (feed_id, is_read, published_at DESC);
CREATE INDEX idx_articles_saved ON articles (is_saved, saved_at DESC) WHERE is_saved = true;
CREATE INDEX idx_articles_canonical_url ON articles (canonical_url);
CREATE INDEX idx_articles_linked_urls ON articles USING gin (linked_urls);
CREATE INDEX idx_articles_search_tsv ON articles USING gin (search_tsv);

CREATE TABLE article_embeddings (
	article_id BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	dims INT NOT NULL,
	embedding vector NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (article_id, model)
);

CREATE INDEX idx_article_embeddings_hnsw_768 ON article_embeddings
	USING hnsw ((embedding::vector(768)) vector_cosine_ops)
	WHERE dims = 768;
CREATE INDEX idx_article_embeddings_hnsw_1024 ON article_embeddings
	USING hnsw ((embedding::vector(1024)) vector_cosine_ops)
	WHERE dims = 1024;
-- pgvector's float32 HNSW index tops out at 2000 dimensions, so the 3584-dim
-- emb-nomic-code embeddings use halfvec, which HNSW supports up to 4000.
CREATE INDEX idx_article_embeddings_hnsw_3584 ON article_embeddings
	USING hnsw ((embedding::halfvec(3584)) halfvec_cosine_ops)
	WHERE dims = 3584;

CREATE TABLE story_clusters (
	id BIGSERIAL PRIMARY KEY,
	headline TEXT NOT NULL,
	overview_md TEXT,
	overview_html TEXT,
	embedding_model TEXT,
	centroid_dims INT,
	centroid vector,
	first_published_at TIMESTAMPTZ NOT NULL,
	last_published_at TIMESTAMPTZ NOT NULL,
	article_count INT NOT NULL DEFAULT 0,
	distinct_feed_count INT NOT NULL DEFAULT 0,
	overview_article_count INT NOT NULL DEFAULT 0,
	overview_updated_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_story_clusters_last_published ON story_clusters (last_published_at DESC);
CREATE INDEX idx_story_clusters_centroid_hnsw_768 ON story_clusters
	USING hnsw ((centroid::vector(768)) vector_cosine_ops)
	WHERE centroid_dims = 768;
CREATE INDEX idx_story_clusters_centroid_hnsw_1024 ON story_clusters
	USING hnsw ((centroid::vector(1024)) vector_cosine_ops)
	WHERE centroid_dims = 1024;
CREATE INDEX idx_story_clusters_centroid_hnsw_3584 ON story_clusters
	USING hnsw ((centroid::halfvec(3584)) halfvec_cosine_ops)
	WHERE centroid_dims = 3584;

CREATE TABLE story_cluster_articles (
	cluster_id BIGINT NOT NULL REFERENCES story_clusters(id) ON DELETE CASCADE,
	article_id BIGINT UNIQUE NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	match_score REAL,
	added_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (cluster_id, article_id)
);

CREATE TABLE topics (
	id BIGSERIAL PRIMARY KEY,
	slug TEXT UNIQUE NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	embedding_model TEXT,
	centroid_dims INT,
	centroid vector,
	status TEXT NOT NULL DEFAULT 'active'
		CONSTRAINT topics_status_check CHECK (status IN ('active', 'archived')),
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE article_topics (
	article_id BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	topic_id BIGINT NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
	confidence REAL NOT NULL,
	assigned_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (article_id, topic_id)
);

CREATE INDEX idx_article_topics_topic ON article_topics (topic_id, article_id);

CREATE TABLE feedback (
	id BIGSERIAL PRIMARY KEY,
	target_type TEXT NOT NULL
		CONSTRAINT feedback_target_type_check CHECK (target_type IN ('article', 'cluster', 'topic')),
	target_id BIGINT NOT NULL,
	value SMALLINT NOT NULL CONSTRAINT feedback_value_check CHECK (value IN (-1, 1)),
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (target_type, target_id)
);

CREATE TABLE article_scores (
	article_id BIGINT PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	affinity_score REAL NOT NULL DEFAULT 0,
	is_dimmed BOOLEAN NOT NULL DEFAULT false,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE jobs (
	id BIGSERIAL PRIMARY KEY,
	kind TEXT NOT NULL,
	dedupe_key TEXT UNIQUE,
	payload JSONB NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	attempts INT NOT NULL DEFAULT 0,
	run_after TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_error TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
