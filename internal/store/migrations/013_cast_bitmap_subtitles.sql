-- bitmap_subtitle_ids (cast_passes and cast_sessions, 14.C5): which of the
-- title's subtitles are bitmaps (PGS, VobSub, DVB), as the catalog recorded
-- their format when the pass was made. A cast session's answer of such a
-- subtitle is bytes, passed through to the TV as a segment is; every other
-- subtitle's is text, held and cleaned of the upstream pass. An empty list
-- for a pass or a session made before it: each of its subtitles is text.
BEGIN;

ALTER TABLE cast_passes ADD COLUMN IF NOT EXISTS bitmap_subtitle_ids TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE cast_sessions ADD COLUMN IF NOT EXISTS bitmap_subtitle_ids TEXT[] NOT NULL DEFAULT '{}';

COMMIT;
