-- Add user-defined custom topic support (source = 'manual' + explicit prompt).
-- Auto-discovered topics keep source = 'auto' and are never allowed to overwrite
-- or archive manual topics.

ALTER TABLE topics
	ADD COLUMN source TEXT NOT NULL DEFAULT 'auto'
		CONSTRAINT topics_source_check CHECK (source IN ('auto', 'manual')),
	ADD COLUMN prompt TEXT NOT NULL DEFAULT '';
