package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A person's data, deleted: what chino-api keeps of a signed-in person, by
// their subject — playback progress, watch history, named watchlists and
// their items, likes, the legacy single-watchlist rows, the settings
// their account keeps, and their account's code with its wrong tries (with
// an admin's deletion, once the account is gone:
// DeleteUserDataBeforeAccount). The bug-report
// ledger (feedback_reports) holds no person's data: a fingerprint and a work
// package.
//
// The rows go inside a transaction the caller commits once the person's
// account is gone too, or rolls back when it is not — so a refused account
// deletion deletes nothing, and a retry after a failure starts from what was
// there. The same transaction holds the account's lock and writes its id to
// deleted_accounts (deleted.go): from its start nothing more is kept for the
// person, and a rollback takes the id back with the rows.

// Deleted counts what a deletion took.
type Deleted struct {
	Progress        int64 `json:"progress"`
	Watched         int64 `json:"watched"`
	Watchlists      int64 `json:"watchlists"`
	WatchlistItems  int64 `json:"watchlistItems"`
	Likes           int64 `json:"likes"`
	LegacyWatchlist int64 `json:"legacyWatchlist"`
	Settings        int64 `json:"settings"`
}

// Deletion is a person's data, deleted in a transaction not yet committed.
// ID is the deletion's own value (newDeletion), kept with the account's id:
// what ForgetDeletion takes to undo this deletion and no other; "" with no
// database.
type Deletion struct {
	tx      pgx.Tx
	ID      string
	Deleted Deleted
}

// DeleteUserData begins the deletion of userID's account (markDeleted),
// deletes their rows and answers the open deletion: until it is committed or
// rolled back, a write for userID waits. A nil Store — no database — has
// nothing to delete, and its deletion commits as a no-op. It is the person's
// own deletion, committed once the account itself is gone: the account's
// code goes with the rest.
func (s *Store) DeleteUserData(ctx context.Context, userID string) (*Deletion, error) {
	return s.deleteUserData(ctx, userID, true)
}

// DeleteUserDataBeforeAccount is DeleteUserData for an admin's deletion,
// which is committed before portal-api deletes the account itself: it
// deletes every row of the person's but the account's code and the counts of
// its wrong tries. Those stay until the account is gone. Where portal-api
// then cannot delete the account, it has the deletion forgotten
// (ForgetDeletion), and the person, who still has their account, still has
// its code, as a shared device needs it. Where it is not forgotten, the
// account is gone: the code and its counts are deleted with the deletion's
// id, once that is past DeletedAccountKept (sweepDeleted). Until then a
// check and a change of the code are refused as every write is
// (ErrAccountDeleted); an admin's clearing clears it (ClearLock).
func (s *Store) DeleteUserDataBeforeAccount(ctx context.Context, userID string) (*Deletion, error) {
	return s.deleteUserData(ctx, userID, false)
}

// deleteUserData is DeleteUserData, the account's code and its counts
// deleted too where lockToo is true.
func (s *Store) deleteUserData(ctx context.Context, userID string, lockToo bool) (*Deletion, error) {
	if userID == "" {
		return nil, errors.New("no subject")
	}
	if s == nil || s.p == nil {
		return &Deletion{}, nil
	}
	tx, err := s.p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	d := &Deletion{tx: tx, ID: newDeletion()}
	if err := markDeleted(ctx, tx, userID, d.ID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	steps := []struct {
		count *int64
		sql   string
	}{
		{&d.Deleted.WatchlistItems, `DELETE FROM watchlist_items WHERE list_id IN (SELECT id FROM watchlists WHERE user_id = $1)`},
		{&d.Deleted.Watchlists, `DELETE FROM watchlists WHERE user_id = $1`},
		{&d.Deleted.Progress, `DELETE FROM playback_progress WHERE user_id = $1`},
		{&d.Deleted.Watched, `DELETE FROM watched_history WHERE user_id = $1`},
		// The account's viewings (ListViewings), which the answer does not
		// count: Watched counts the marks.
		{new(int64), `DELETE FROM viewings WHERE user_id = $1`},
		{&d.Deleted.Likes, `DELETE FROM likes WHERE user_id = $1`},
		{&d.Deleted.LegacyWatchlist, `DELETE FROM watchlist WHERE user_id = $1`},
		{&d.Deleted.Settings, `DELETE FROM account_settings WHERE user_id = $1`},
		// The account's cast passes and cast sessions (cast.go), which the
		// answer does not count: a session deleted ends with it.
		{new(int64), `DELETE FROM cast_passes WHERE user_id = $1`},
		{new(int64), `DELETE FROM cast_sessions WHERE user_id = $1`},
	}
	if lockToo {
		// The account's code and the counts of its wrong tries (lock.go),
		// which the answer does not count: it says nothing of a code.
		steps = append(steps, []struct {
			count *int64
			sql   string
		}{
			{new(int64), `DELETE FROM account_lock_tries WHERE user_id = $1`},
			{new(int64), `DELETE FROM account_locks WHERE user_id = $1`},
		}...)
	}
	for _, step := range steps {
		tag, err := tx.Exec(ctx, step.sql, userID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		*step.count = tag.RowsAffected()
	}
	return d, nil
}

// Commit makes the deletion stick.
func (d *Deletion) Commit(ctx context.Context) error {
	if d == nil || d.tx == nil {
		return nil
	}
	return d.tx.Commit(ctx)
}

// Rollback puts the rows back, as if nothing was asked.
func (d *Deletion) Rollback(ctx context.Context) error {
	if d == nil || d.tx == nil {
		return nil
	}
	return d.tx.Rollback(ctx)
}
