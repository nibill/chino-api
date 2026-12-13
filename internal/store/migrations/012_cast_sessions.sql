-- cast_passes and cast_sessions (14.C5): a cast pass the sender's phone asks
-- for, for one title, good once and for 60 seconds, and the session of the
-- sender's a TV app gets for it, for that title alone, until casting stops
-- and 6 hours at most. Neither keeps its credential: each is kept by the
-- SHA-256 of it. What the TV may open is kept with them: the title, the
-- episodes of its file (which a position is written for), its subtitles and
-- fonts, the sender's rights as a stream pass carries them (marks), and the
-- title's details, subtitles and segments as the sender was answered them
-- when the pass was made (answers, JSON as it was written), which the TV
-- has no sign-in to ask the catalog for. A pass's answers are dropped once
-- it is used or late, a session's once it ended or ran out; a row of either
-- is deleted a day after it was made (store.SweepCast, at the start and
-- hourly), by the index on created_at.
BEGIN;

CREATE TABLE IF NOT EXISTS cast_passes (
  pass_hash    BYTEA       PRIMARY KEY,
  user_id      VARCHAR(64) NOT NULL,
  item_id      VARCHAR(36) NOT NULL,
  file_ids     TEXT[]      NOT NULL,
  subtitle_ids TEXT[]      NOT NULL,
  font_ids     TEXT[]      NOT NULL,
  marks        TEXT        NOT NULL,
  answers      JSON,
  created_at   TIMESTAMP   NOT NULL DEFAULT now(),
  used_at      TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_cast_passes_user_created
  ON cast_passes (user_id, created_at);

CREATE INDEX IF NOT EXISTS idx_cast_passes_created
  ON cast_passes (created_at);

CREATE TABLE IF NOT EXISTS cast_sessions (
  id           BIGSERIAL   PRIMARY KEY,
  session_hash BYTEA       NOT NULL UNIQUE,
  user_id      VARCHAR(64) NOT NULL,
  item_id      VARCHAR(36) NOT NULL,
  file_ids     TEXT[]      NOT NULL,
  subtitle_ids TEXT[]      NOT NULL,
  font_ids     TEXT[]      NOT NULL,
  marks        TEXT        NOT NULL,
  answers      JSON,
  created_at   TIMESTAMP   NOT NULL DEFAULT now(),
  expires_at   TIMESTAMP   NOT NULL,
  ended_at     TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_cast_sessions_user
  ON cast_sessions (user_id);

CREATE INDEX IF NOT EXISTS idx_cast_sessions_created
  ON cast_sessions (created_at);

COMMIT;
