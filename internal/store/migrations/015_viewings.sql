-- viewings: one row for every time an account watched an item, so a title
-- watched on three days has three rows. watched_history stays what it was,
-- the account's watched mark (one row for each account and item: Continue
-- Watching, the Watched pill); a viewing is only added to, by a mark made
-- (MarkWatched), never changed or removed by taking the mark off.
-- Each existing mark becomes one viewing, at its watched_at.
BEGIN;

CREATE TABLE IF NOT EXISTS viewings (
  id         BIGSERIAL   PRIMARY KEY,
  user_id    VARCHAR(64) NOT NULL,
  item_id    VARCHAR(36) NOT NULL,
  watched_at TIMESTAMP   NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_viewings_user_watched_at
  ON viewings (user_id, watched_at DESC, id DESC);

INSERT INTO viewings (user_id, item_id, watched_at)
SELECT w.user_id, w.item_id, w.watched_at
  FROM watched_history w
 WHERE NOT EXISTS (
   SELECT 1 FROM viewings v
    WHERE v.user_id = w.user_id AND v.item_id = w.item_id AND v.watched_at = w.watched_at);

COMMIT;
