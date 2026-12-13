-- watched_history.watched_at moved to the position's time where the play
-- that marked the title went on saving after the mark and the row is
-- otherwise a half-watched card with the mark on it. The players mark a
-- title where its credits begin and go on saving; since a mark counts on
-- Continue Watching only where it is no older than the position, such a
-- title stayed there. The saves now move the mark along (SaveProgress); this
-- heals the rows written before. A row is of the same play where, had the
-- play run on from the mark to the saved position, the mark sat in the
-- title's second half: the position less the seconds between the mark and
-- the save is at least half the title's length, the length known. A title
-- started again from its beginning after the mark gives a value at or below
-- zero, and keeps its card. Nothing else is touched.
BEGIN;

UPDATE watched_history w
   SET watched_at = p.updated_at
  FROM playback_progress p
 WHERE p.user_id = w.user_id
   AND p.item_id = w.item_id
   AND w.watched_at < p.updated_at
   AND p.duration_sec > 0
   AND p.position_sec - EXTRACT(EPOCH FROM (p.updated_at - w.watched_at)) >= p.duration_sec / 2;

COMMIT;
