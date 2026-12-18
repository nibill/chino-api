// Package store is chino-api's tiny Postgres layer. Owns user-state
// tables (playback progress today, watchlist + history later). Lives in
// its own `chino` database on the acid Postgres cluster — one DB per
// microservice, accessed as cloud_chinoapi.
package store

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ p *pgxpool.Pool }

// New connects to Postgres and pings once to fail fast on bad creds.
// Returns nil + nil error when pgURL is empty so the rest of chino-api
// can decide whether to disable progress/telemetry features gracefully.
func New(ctx context.Context, pgURL string) (*Store, error) {
	if pgURL == "" {
		log.Println("store: PG_URL empty — running without persistence")
		return nil, nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := pgxpool.New(pingCtx, pgURL)
	if err != nil {
		return nil, err
	}
	if err := p.Ping(pingCtx); err != nil {
		return nil, err
	}
	return &Store{p: p}, nil
}

func (s *Store) Close() {
	if s != nil && s.p != nil {
		s.p.Close()
	}
}

// GetProgress returns the resume point (seconds) for (user, item): the
// last saved playback position, or 0 - "never watched", or finished (in its
// last 5 % or 2 minutes, Finished), where Play starts it over. A nil Store
// always returns 0 — callers don't need to special-case the no-DB
// development path.
func (s *Store) GetProgress(ctx context.Context, userID, itemID string) (int, error) {
	r, err := s.GetResume(ctx, userID, itemID)
	return r.PositionSec, err
}

// Resume is the resume point of (user, item): the position and the length
// it was saved against, both 0 where there is none; Finished where the
// saved position is in the title's finished end, which has none.
type Resume struct {
	PositionSec int
	DurationSec int
	Finished    bool
}

// GetResume is GetProgress with the length the position was saved against,
// and whether the title is finished.
func (s *Store) GetResume(ctx context.Context, userID, itemID string) (Resume, error) {
	if s == nil || s.p == nil || userID == "" || itemID == "" {
		return Resume{}, nil
	}
	var pos, dur int
	err := s.p.QueryRow(ctx,
		`SELECT position_sec, duration_sec FROM playback_progress
		 WHERE user_id = $1 AND item_id = $2`, userID, itemID).Scan(&pos, &dur)
	if errors.Is(err, pgx.ErrNoRows) {
		return Resume{}, nil
	}
	if err != nil {
		return Resume{}, err
	}
	if Finished(pos, dur) {
		return Resume{Finished: true}, nil
	}
	return Resume{PositionSec: pos, DurationSec: dur}, nil
}

// ProgressRow is one row from the playback_progress table.
// Finished is true when the saved position is in the title's finished end
// (its last 5 % or 2 minutes, Finished; the length known) or the title is
// marked watched, the mark no older than the position (ListContinueWatching).
// The handler uses this flag to decide whether to surface
// the row as-is (in-progress) or substitute the parent series' next episode
// (finished episode) / drop it (finished movie).
type ProgressRow struct {
	ItemID      string
	PositionSec int
	DurationSec int
	Finished    bool
}

// ListContinueWatching returns the rows for items the user has progress
// on, most-recently-watched first. Includes both in-progress AND
// finished entries (with Finished flagged) so the handler can decide
// whether to substitute the next episode for a finished one.
func (s *Store) ListContinueWatching(ctx context.Context, userID string, limit int) ([]ProgressRow, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	// "Finished" means the row should drive Next-Up substitution rather
	// than appearing as a half-watched card. Two routes produce that
	// state:
	//   1. The position is in the title's finished end (Finished: its
	//      last 5 % or 2 minutes), where postProgress marks it watched too
	//      - but for a title taken off Continue Watching (dismiss).
	//   2. The title is marked watched: by the player where its credits
	//      begin (or at 95 %), or by the user's watched toggle (chino-web
	//      DetailPage / EpisodesList) at an arbitrary position → a
	//      watched_history row exists, but position may be well short of
	//      the end (e.g. they stopped during credits).
	// Either path must trigger the same handler-side branch (drop
	// movies, substitute next episode for series). So we treat
	// "in watched_history" as equivalent to "at-end" for the finished
	// flag, and we no longer drop watched rows from the result set —
	// the handler decides what to do with them.
	// A watched mark counts only where it is no older than the position:
	// a title watched before and started again (a position saved after
	// the mark) is being watched again, and comes back as a half-watched
	// card; the mark stays for the Watched pill. The positions the play
	// that marked the title saves after the mark move the mark along
	// (markGoesOn), so a title left in its credits stays finished.
	rows, err := s.p.Query(ctx,
		`SELECT p.item_id, p.position_sec, p.duration_sec,
		        (
		          `+finishedSQL+`
		          OR EXISTS (
		            SELECT 1 FROM watched_history w
		            WHERE w.user_id = p.user_id AND w.item_id = p.item_id
		              AND w.watched_at >= p.updated_at
		          )
		        ) AS finished
		 FROM playback_progress p
		 WHERE p.user_id = $1
		   AND p.position_sec > $3
		 ORDER BY p.updated_at DESC
		 LIMIT $2`,
		userID, limit, MinResumeSec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProgressRow
	for rows.Next() {
		var p ProgressRow
		if err := rows.Scan(&p.ItemID, &p.PositionSec, &p.DurationSec, &p.Finished); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkWatched inserts (or refreshes) a watched_history row for each of
// itemIDs, in one statement: the episodes of one file are watched together.
// Re-watching bumps watched_at to now() so the most-recent watch wins, and
// adds a viewing (addViewings) unless the mark is of the play it already
// holds. A mark older than a position of the same play saved meanwhile joins
// it (markJoinsItsPlay). ErrAccountDeleted once the account's deletion has
// begun (asAccount).
func (s *Store) MarkWatched(ctx context.Context, userID string, itemIDs ...string) error {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		if err := addViewings(ctx, tx, userID, itemIDs, "now()"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO watched_history (user_id, item_id, watched_at)
			 SELECT $1, id, now() FROM unnest($2::text[]) AS t(id)
			 ON CONFLICT (user_id, item_id) DO UPDATE
			   SET watched_at = now()`,
			userID, itemIDs); err != nil {
			return err
		}
		return markJoinsItsPlay(ctx, tx, userID, itemIDs)
	})
}

// MarkWatchedPlayed is MarkWatched for a title finished ago before now (a
// position a phone kept without a connection): watched then, or later where
// it was watched again since. The phone sends its positions first and its
// marks after them, so the mark of a play left in its credits comes in older
// than the play's last position, and joins it (markJoinsItsPlay).
func (s *Store) MarkWatchedPlayed(ctx context.Context, userID string, ago time.Duration, itemIDs ...string) error {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		if err := addViewings(ctx, tx, userID, itemIDs, "now() - ($3::double precision * interval '1 millisecond')", max(ago, 0).Milliseconds()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO watched_history AS w (user_id, item_id, watched_at)
			 SELECT $1, id, now() - ($3::double precision * interval '1 millisecond') FROM unnest($2::text[]) AS t(id)
			 ON CONFLICT (user_id, item_id) DO UPDATE
			   SET watched_at = GREATEST(w.watched_at, EXCLUDED.watched_at)`,
			userID, itemIDs, max(ago, 0).Milliseconds()); err != nil {
			return err
		}
		return markJoinsItsPlay(ctx, tx, userID, itemIDs)
	})
}

// MarkWatchedOn is a mark set by hand for a day the viewer chose (16.C30):
// a viewing at at, the noon of that day in the viewer's zone, which the
// caller works out; where at is later than now (the day is today and noon is
// still to come) it is now, so that no viewing is in the future. Unlike the
// player's mark it always adds a viewing - a title marked again is a rewatch
// - and the mark's time is the latest viewing's: a day before the mark's
// does not move it back. The play's own position is not looked at
// (markJoinsItsPlay): the day was chosen.
func (s *Store) MarkWatchedOn(ctx context.Context, userID string, at time.Time, itemIDs ...string) error {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO viewings (user_id, item_id, watched_at)
			 SELECT $1::varchar, id, LEAST($3::timestamptz, now()) FROM unnest($2::text[]) AS t(id)`,
			userID, itemIDs, at); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO watched_history AS w (user_id, item_id, watched_at)
			 SELECT $1, id, LEAST($3::timestamptz, now()) FROM unnest($2::text[]) AS t(id)
			 ON CONFLICT (user_id, item_id) DO UPDATE
			   SET watched_at = GREATEST(w.watched_at, EXCLUDED.watched_at)`,
			userID, itemIDs, at)
		return err
	})
}

// addViewings adds a viewing of each of userID's itemIDs at at (a SQL
// expression for the time; arg is its $3, if it has one): every mark made
// is a viewing, the player's at the end of a play and the watched toggle's
// alike - both reach the store as a mark, and the simplest rule that is the
// same for both is that a mark adds one. Taking a mark off removes none
// (UnmarkWatched). The one exception is a play marked again as it goes on:
// the player marks a title where its credits begin and again with every
// position it saves after, which moves the mark along (markGoesOn) - a mark
// no older than the title's position is of the play it already holds and
// adds none, so that one play is one viewing; a title started again saves
// a position after its mark, and its next mark is a new viewing. It runs
// before the mark is written, in the same transaction, after lockRows.
func addViewings(ctx context.Context, tx pgx.Tx, userID string, itemIDs []string, at string, arg ...any) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO viewings (user_id, item_id, watched_at)
		 SELECT $1::varchar, t.id, `+at+` FROM unnest($2::text[]) AS t(id)
		  WHERE NOT EXISTS (
		    SELECT 1 FROM watched_history w
		      JOIN playback_progress p ON p.user_id = w.user_id AND p.item_id = w.item_id
		     WHERE w.user_id = $1 AND w.item_id = t.id
		       AND w.watched_at >= p.updated_at)`,
		append([]any{userID, itemIDs}, arg...)...)
	return err
}

// markJoinsItsPlay moves the marks of userID's itemIDs that are older than
// their row to the row's time, where the row is of the same play: had the
// play run on from the mark to the saved position, the mark sat in the
// title's second half (the position less the seconds between the mark and
// the save at least half the length, the length known). It is migration
// 011's rule, for a mark written after a position of its play: a mark the
// phone kept without a connection, sent after the positions, or one whose
// transaction began before a save that was written first. A title started
// again from its beginning after the mark keeps its card.
func markJoinsItsPlay(ctx context.Context, tx pgx.Tx, userID string, itemIDs []string) error {
	_, err := tx.Exec(ctx,
		`UPDATE watched_history w
		    SET watched_at = p.updated_at
		   FROM playback_progress p
		  WHERE w.user_id = $1 AND w.item_id = ANY($2::text[])
		    AND p.user_id = w.user_id AND p.item_id = w.item_id
		    AND w.watched_at < p.updated_at
		    AND p.duration_sec > 0
		    AND p.position_sec - EXTRACT(EPOCH FROM (p.updated_at - w.watched_at)) >= p.duration_sec / 2`,
		userID, itemIDs)
	return err
}

// distinct is ids without the empty ones and without repeats, in their
// order: one statement writes each row once.
func distinct(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// WatchedRow is one entry of the user's watch history — what they
// watched and when. The handler joins these against katalog metadata
// before returning to the client.
type WatchedRow struct {
	ItemID    string
	WatchedAt time.Time
}

// ListWatched returns the user's watch history, most-recently-watched
// first. Used by the chino-web ProfilePage to render a "things you've
// watched" grid. Pagination via limit/offset so a heavy watcher's
// history doesn't pull the whole table in one shot.
func (s *Store) ListWatched(ctx context.Context, userID string, limit, offset int) ([]WatchedRow, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.p.Query(ctx,
		`SELECT item_id, watched_at
		 FROM watched_history
		 WHERE user_id = $1
		 ORDER BY watched_at DESC
		 LIMIT $2 OFFSET $3`,
		userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchedRow
	for rows.Next() {
		var r WatchedRow
		if err := rows.Scan(&r.ItemID, &r.WatchedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Viewing is one time an account watched an item.
type Viewing struct {
	ID        int64
	ItemID    string
	WatchedAt time.Time
}

// ListViewings returns the account's viewings, newest first (the same time
// by the order they were kept, the later first), limit of them from offset.
// It returns every viewing kept, whatever has become of the title: what the
// account may see of it is for the caller to decide as the watched list's
// does, one title at a time against the catalog (listWatched).
func (s *Store) ListViewings(ctx context.Context, userID string, limit, offset int) ([]Viewing, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.p.Query(ctx,
		`SELECT id, item_id, watched_at
		 FROM viewings
		 WHERE user_id = $1
		 ORDER BY watched_at DESC, id DESC
		 LIMIT $2 OFFSET $3`,
		userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Viewing
	for rows.Next() {
		var v Viewing
		if err := rows.Scan(&v.ID, &v.ItemID, &v.WatchedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AllViewings returns every viewing of the account, newest first (as
// ListViewings), without a page: a count by month and zone needs all of them.
func (s *Store) AllViewings(ctx context.Context, userID string) ([]Viewing, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	rows, err := s.p.Query(ctx,
		`SELECT id, item_id, watched_at
		 FROM viewings
		 WHERE user_id = $1
		 ORDER BY watched_at DESC, id DESC`,
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Viewing
	for rows.Next() {
		var v Viewing
		if err := rows.Scan(&v.ID, &v.ItemID, &v.WatchedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ViewingsBetween is AllViewings for the viewings at or after from and
// before to, newest first.
func (s *Store) ViewingsBetween(ctx context.Context, userID string, from, to time.Time) ([]Viewing, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	// watched_at is a timestamp without a zone, kept as UTC.
	rows, err := s.p.Query(ctx,
		`SELECT id, item_id, watched_at
		 FROM viewings
		 WHERE user_id = $1 AND watched_at >= $2::timestamp AND watched_at < $3::timestamp
		 ORDER BY watched_at DESC, id DESC`,
		userID, from.UTC(), to.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Viewing
	for rows.Next() {
		var v Viewing
		if err := rows.Scan(&v.ID, &v.ItemID, &v.WatchedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ErrViewingNotFound: the account has no viewing of that id (it is another
// account's, or none, or was deleted meanwhile).
var ErrViewingNotFound = errors.New("viewing not found")

// MoveViewing moves the account's viewing id to at (16.C31): the noon of the
// day the viewer chose in their zone, which the caller works out; where at is
// later than now it is now, so that no viewing is in the future, as
// MarkWatchedOn has it. A viewing recorded by playback moves as well as one
// made by hand. The item's mark follows its newest viewing (syncMark), in the
// same transaction. ErrViewingNotFound where the account has no such viewing.
func (s *Store) MoveViewing(ctx context.Context, userID string, id int64, at time.Time) error {
	return s.changeViewing(ctx, userID, id,
		`UPDATE viewings SET watched_at = LEAST($3::timestamptz, now())
		  WHERE id = $1 AND user_id = $2`, at)
}

// DeleteViewing deletes the account's viewing id (16.C31). The item's mark
// follows its newest remaining viewing; with none left the mark is taken off
// (syncMark). Other items, also of the same file, are not touched.
// ErrViewingNotFound where the account has no such viewing.
func (s *Store) DeleteViewing(ctx context.Context, userID string, id int64) error {
	return s.changeViewing(ctx, userID, id,
		`DELETE FROM viewings WHERE id = $1 AND user_id = $2`)
}

// changeViewing runs change (a statement on viewing $1 of account $2, with
// args after) and then syncs the mark of the viewing's item, in one
// transaction after the item's rows are locked as every write of a mark does.
func (s *Store) changeViewing(ctx context.Context, userID string, id int64, change string, args ...any) error {
	if s == nil || s.p == nil || userID == "" {
		return ErrViewingNotFound
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		var item string
		if err := tx.QueryRow(ctx,
			`SELECT item_id FROM viewings WHERE id = $1 AND user_id = $2`, id, userID).Scan(&item); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrViewingNotFound
			}
			return err
		}
		if err := lockRows(ctx, tx, userID, []string{item}); err != nil {
			return err
		}
		before, err := newestViewing(ctx, tx, userID, item)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, change, append([]any{id, userID}, args...)...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // deleted by another request meanwhile
			return ErrViewingNotFound
		}
		after, err := newestViewing(ctx, tx, userID, item)
		if err != nil {
			return err
		}
		return syncMark(ctx, tx, userID, item, before, after)
	})
}

// newestViewing is the time of the newest viewing of userID's item, nil
// where it has none.
func newestViewing(ctx context.Context, tx pgx.Tx, userID, item string) (*time.Time, error) {
	var at *time.Time
	err := tx.QueryRow(ctx,
		`SELECT max(watched_at) FROM viewings WHERE user_id = $1 AND item_id = $2`, userID, item).Scan(&at)
	return at, err
}

// syncMark makes the mark of userID's item follow its newest viewing, which
// was at before and is at after (nil for none): where the newest viewing did
// not change the mark stays exactly as it is (a play's mark can be later than
// its viewing, markGoesOn and markJoinsItsPlay, and Continue Watching counts
// a mark only if it is no older than the position); where it did, the mark's
// time becomes the new newest viewing's, and with no viewing left the mark is
// deleted. An item with viewings but no mark (taken off, UnmarkWatched) gets
// none: only a mark made by MarkWatched is one.
func syncMark(ctx context.Context, tx pgx.Tx, userID, item string, before, after *time.Time) error {
	switch {
	case after == nil:
		_, err := tx.Exec(ctx, `DELETE FROM watched_history WHERE user_id = $1 AND item_id = $2`, userID, item)
		return err
	case before != nil && before.Equal(*after):
		return nil
	}
	_, err := tx.Exec(ctx,
		`UPDATE watched_history SET watched_at = $3 WHERE user_id = $1 AND item_id = $2`,
		userID, item, *after)
	return err
}

// UnmarkWatched removes the watched_history row of each of itemIDs, so the
// items stop showing the "watched" badge and re-enter Continue Watching if
// a progress row still exists. Idempotent — deleting an absent row is a
// no-op. The viewings kept stay (ListViewings). ErrAccountDeleted once the
// account's deletion has begun (asAccount).
func (s *Store) UnmarkWatched(ctx context.Context, userID string, itemIDs ...string) error {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM watched_history WHERE user_id = $1 AND item_id = ANY($2)`,
			userID, itemIDs)
		return err
	})
}

// WatchedAtBatch returns the watched_at timestamp for each requested
// item id the user has marked. Items the user has not watched are
// absent from the result map. A nil store / empty input returns an
// empty map so callers can iterate without nil checks.
func (s *Store) WatchedAtBatch(ctx context.Context, userID string, itemIDs []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return out, nil
	}
	rows, err := s.p.Query(ctx,
		`SELECT item_id, watched_at FROM watched_history
		 WHERE user_id = $1 AND item_id = ANY($2)`,
		userID, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var ts time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, err
		}
		out[id] = ts
	}
	return out, rows.Err()
}

// LastWatchedEpisode picks the most recently updated episode id within a
// candidate set (typically every episode of a series). Used by
// /series/{id}/next-episode to find where the user left off when no
// explicit "after" anchor is provided.
func (s *Store) LastWatchedEpisode(ctx context.Context, userID string, candidates []string) (string, error) {
	if s == nil || s.p == nil || userID == "" || len(candidates) == 0 {
		return "", nil
	}
	var id string
	err := s.p.QueryRow(ctx,
		`SELECT item_id FROM playback_progress
		 WHERE user_id = $1 AND item_id = ANY($2)
		 ORDER BY updated_at DESC
		 LIMIT 1`, userID, candidates).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SetFlag toggles a user→item relationship row in one of the simple
// "tag tables" (watchlist, likes). Pass present=true to upsert, false
// to delete. Idempotent either way. `table` MUST be a literal from the
// caller (we don't accept arbitrary identifiers; see WatchlistTable /
// LikesTable constants). Either is ErrAccountDeleted once the account's
// deletion has begun (asAccount).
func (s *Store) SetFlag(ctx context.Context, table, userID, itemID string, present bool) error {
	if s == nil || s.p == nil || userID == "" || itemID == "" {
		return nil
	}
	if table != WatchlistTable && table != LikesTable {
		return errors.New("invalid flag table")
	}
	if !present {
		return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				"DELETE FROM "+table+" WHERE user_id = $1 AND item_id = $2",
				userID, itemID)
			return err
		})
	}
	ts := "added_at"
	if table == LikesTable {
		ts = "liked_at"
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			"INSERT INTO "+table+" (user_id, item_id, "+ts+") VALUES ($1, $2, now()) "+
				"ON CONFLICT (user_id, item_id) DO NOTHING",
			userID, itemID)
		return err
	})
}

// ListFlag returns the items in the user's watchlist / likes,
// newest-first. Used by the UI to render the "My list" + "Liked" rails.
func (s *Store) ListFlag(ctx context.Context, table, userID string, limit int) ([]string, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	if table != WatchlistTable && table != LikesTable {
		return nil, errors.New("invalid flag table")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	ts := "added_at"
	if table == LikesTable {
		ts = "liked_at"
	}
	rows, err := s.p.Query(ctx,
		"SELECT item_id FROM "+table+" WHERE user_id = $1 ORDER BY "+ts+" DESC LIMIT $2",
		userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// FlagsForItems returns the subset of itemIDs that appear in the user's
// table. Used to hydrate MediaCard + DetailPage with the current state
// in one round-trip instead of one /flag query per item.
func (s *Store) FlagsForItems(ctx context.Context, table, userID string, itemIDs []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return out, nil
	}
	if table != WatchlistTable && table != LikesTable {
		return nil, errors.New("invalid flag table")
	}
	rows, err := s.p.Query(ctx,
		"SELECT item_id FROM "+table+" WHERE user_id = $1 AND item_id = ANY($2)",
		userID, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// Flag table identifiers. Kept as constants (not free strings) so the
// runtime can't accidentally route into a typo table.
const (
	WatchlistTable = "watchlist"
	LikesTable     = "likes"
)

// FeedbackReportRow tracks one deduplicated error fingerprint and the
// ticket it maps to: a work package, or an issue, of Tracker, the identity of
// the tracker it was filed in (openproject, or gitlab: and a hash of the
// GitLab's address and project, 16.C26). The dedup-window logic lives in
// internal/http/feedback.go; the store just keeps the bookkeeping.
type FeedbackReportRow struct {
	Fingerprint   string
	Tracker       string
	WorkPackageID int
	// ProjectID is the numeric id of the GitLab project the issue was filed
	// in, as GitLab answered it (migration 010); 0 for OpenProject, and for
	// a row of before.
	ProjectID int64
	Count     int
	FirstSeen time.Time
	LastSeen  time.Time
}

// GetFeedbackReport returns the dedup row for a fingerprint, or nil
// when the fingerprint has never been reported. A nil Store returns
// nil — the handler degrades to "always open a fresh ticket" without
// special-casing the no-DB development path.
func (s *Store) GetFeedbackReport(ctx context.Context, fingerprint string) (*FeedbackReportRow, error) {
	if s == nil || s.p == nil || fingerprint == "" {
		return nil, nil
	}
	var r FeedbackReportRow
	err := s.p.QueryRow(ctx,
		`SELECT fingerprint, tracker, work_package_id, COALESCE(project_id, 0), count, first_seen, last_seen
		 FROM feedback_reports
		 WHERE fingerprint = $1`, fingerprint).
		Scan(&r.Fingerprint, &r.Tracker, &r.WorkPackageID, &r.ProjectID, &r.Count, &r.FirstSeen, &r.LastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// UpsertFeedbackReport points a fingerprint at a (new) ticket of the
// tracker of that identity, in the GitLab project of the numeric id
// projectID (0 for none: OpenProject's), and resets the recurrence counter.
// Used both for first-time reports and for re-pointing after the old ticket
// was deleted in its tracker, aged out of the dedup window, was filed in
// another tracker, or in a project no longer at the tracker's path.
func (s *Store) UpsertFeedbackReport(ctx context.Context, fingerprint, tracker string, workPackageID int, projectID int64) error {
	if s == nil || s.p == nil || fingerprint == "" {
		return nil
	}
	_, err := s.p.Exec(ctx,
		`INSERT INTO feedback_reports (fingerprint, tracker, work_package_id, project_id, count, first_seen, last_seen)
		 VALUES ($1, $2, $3, NULLIF($4::bigint, 0), 1, now(), now())
		 ON CONFLICT (fingerprint) DO UPDATE
		   SET tracker         = EXCLUDED.tracker,
		       work_package_id = EXCLUDED.work_package_id,
		       project_id      = EXCLUDED.project_id,
		       count           = 1,
		       first_seen      = now(),
		       last_seen       = now()`,
		fingerprint, tracker, workPackageID, projectID)
	return err
}

// BumpFeedbackReport records a recurrence of a known fingerprint and
// returns the new total count (surfaced in the "Recurred" ticket
// comment). Absent row / nil Store → count 0, no error.
func (s *Store) BumpFeedbackReport(ctx context.Context, fingerprint string) (int, error) {
	if s == nil || s.p == nil || fingerprint == "" {
		return 0, nil
	}
	var count int
	err := s.p.QueryRow(ctx,
		`UPDATE feedback_reports
		 SET count = count + 1, last_seen = now()
		 WHERE fingerprint = $1
		 RETURNING count`, fingerprint).Scan(&count)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return count, err
}

// The play that marked a title watched goes on saving its position: every
// player marks a title once per play, where its credits begin (or at 95 %),
// and saves the position after that until it closes. A position saved for a
// title finished by its watched mark (the mark no older than the row) moves
// the mark along to the save's time where the play has gone on: the new
// position no lower than the row's, and the row's in the title's second half
// (its length known). So a title left in its credits stays finished. A
// lower position starts the title again, and the mark stays behind: the
// title comes back to Continue Watching as one being watched again. A row
// short of the second half does not move the mark either: a title marked
// watched by the toggle at its first seconds, or with no row, and then
// played from the start, is being watched again from its first save on.
//
// markGoesOn is that, in the statement that saves the position: before is
// the rows as they stood (the statement's snapshot, which its own write does
// not change), saved the rows written, with their time, $3 the new position.
// It moves no mark of a row the write did not win: such a row is newer than
// the save, and a mark no older than it newer still, which GREATEST keeps.
// lockRows, the statement before it, holds the rows, so that the snapshot is
// the last one written.
const markGoesOn = `
	before AS (
	  SELECT item_id, position_sec, duration_sec, updated_at
	  FROM playback_progress
	  WHERE user_id = $1 AND item_id = ANY($2::text[])
	),
	moved AS (
	  UPDATE watched_history w
	     SET watched_at = GREATEST(w.watched_at, saved.updated_at)
	    FROM before JOIN saved USING (item_id)
	   WHERE w.user_id = $1 AND w.item_id = before.item_id
	     AND w.watched_at >= before.updated_at
	     AND $3::integer >= before.position_sec
	     AND before.duration_sec > 0
	     AND before.position_sec >= before.duration_sec / 2
	)`

// lockRows locks the rows of userID's itemIDs there are, for the rest of tx,
// in the order of their ids. Every write of a watched mark takes it first, as
// every save does: a save writes the marks of the rows it holds, and a mark
// written in the file's own order without it would deadlock with a save of
// the same file whose ids sort the other way.
func lockRows(ctx context.Context, tx pgx.Tx, userID string, itemIDs []string) error {
	_, err := tx.Exec(ctx,
		`SELECT 1 FROM playback_progress
		 WHERE user_id = $1 AND item_id = ANY($2::text[])
		 ORDER BY item_id
		 FOR UPDATE`, userID, itemIDs)
	return err
}

// SaveProgress upserts the playback position for (user, item) of each of
// itemIDs, in one statement: the episodes of one file share it, the same
// position at the same updated_at. Idempotent — repeated calls just bump
// the position and updated_at. `durationSec` is the player's view of the
// whole movie length; we keep it so a future "Continue watching" UI can
// show progress percentages without re-fetching the catalogue. A watched
// mark of the same play moves along with the position (markGoesOn).
// ErrAccountDeleted once the account's deletion has begun (asAccount).
func (s *Store) SaveProgress(ctx context.Context, userID string, itemIDs []string, positionSec, durationSec int) error {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil
	}
	if positionSec < 0 {
		positionSec = 0
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`WITH saved AS (
			   INSERT INTO playback_progress AS p
			     (user_id, item_id, position_sec, duration_sec, updated_at)
			   SELECT $1, id, $3, $4, now() FROM unnest($2::text[]) AS t(id)
			   ON CONFLICT (user_id, item_id) DO UPDATE
			     SET position_sec = EXCLUDED.position_sec,
			         duration_sec = GREATEST(EXCLUDED.duration_sec, p.duration_sec),
			         updated_at   = now()
			   RETURNING item_id, updated_at
			 ),`+markGoesOn+`
			 SELECT 1`,
			userID, itemIDs, positionSec, durationSec)
		return err
	})
}

// SaveProgressPlayed is SaveProgress for a position played ago before now -
// one a phone kept while it had no connection, sent later: the position at
// now() - ago, written for each of itemIDs only where the row is older (an
// earlier position, or none), so that a newer one another device wrote
// meanwhile stays. The ids it was written for are returned: where the write
// won. A watched mark of the same play moves along, to the position's time,
// only where the write won (markGoesOn).
func (s *Store) SaveProgressPlayed(ctx context.Context, userID string, itemIDs []string, positionSec, durationSec int, ago time.Duration) ([]string, error) {
	itemIDs = distinct(itemIDs)
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil, nil
	}
	if positionSec < 0 {
		positionSec = 0
	}
	var won []string
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockRows(ctx, tx, userID, itemIDs); err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`WITH saved AS (
			   INSERT INTO playback_progress AS p
			     (user_id, item_id, position_sec, duration_sec, updated_at)
			   SELECT $1, id, $3, $4, now() - ($5::double precision * interval '1 millisecond') FROM unnest($2::text[]) AS t(id)
			   ON CONFLICT (user_id, item_id) DO UPDATE
			     SET position_sec = EXCLUDED.position_sec,
			         duration_sec = GREATEST(EXCLUDED.duration_sec, p.duration_sec),
			         updated_at   = EXCLUDED.updated_at
			     WHERE p.updated_at < EXCLUDED.updated_at
			   RETURNING item_id, updated_at
			 ),`+markGoesOn+`
			 SELECT item_id FROM saved`,
			userID, itemIDs, positionSec, durationSec, max(ago, 0).Milliseconds())
		if err != nil {
			return err
		}
		won, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return nil, err
	}
	// In the order asked.
	wrote := make(map[string]bool, len(won))
	for _, id := range won {
		wrote[id] = true
	}
	out := make([]string, 0, len(won))
	for _, id := range itemIDs {
		if wrote[id] {
			out = append(out, id)
		}
	}
	return out, nil
}
