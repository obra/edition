-- Add user-defined custom topic support (source = 'manual' + explicit prompt).
-- Mirrors postgres/002_custom_topics.sql.

ALTER TABLE topics ADD COLUMN source TEXT NOT NULL DEFAULT 'auto'
	CONSTRAINT topics_source_check CHECK (source IN ('auto', 'manual'));
ALTER TABLE topics ADD COLUMN prompt TEXT NOT NULL DEFAULT '';
