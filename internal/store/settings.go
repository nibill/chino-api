package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// The settings an account keeps (migration 006): what goes with the account
// to every device it signs in on, by the person's subject. Every other
// setting stays on the device. A person without a row has each setting at
// its first value. The rows go with the rest of the person's data
// (DeleteUserData).

// Settings are an account's settings, as the store keeps them.
type Settings struct {
	// WatchlistByKind is whether every list shows its movies and its shows
	// apart; false at first.
	WatchlistByKind bool
	// HomeRowsHidden are the ids of the home rows the person switched off
	// (HomeRows); empty (or nil) at first, which shows every row.
	HomeRowsHidden []string
}

// HomeRows are the ids of the rows of home that a person can switch off, in
// the order home shows them (section 4.6.2).
var HomeRows = []string{
	"continue-watching",
	"next-up",
	"recently-added-movies",
	"recently-added-shows",
	"top-rated",
}

// SettingsChange is what one request changes of an account's settings: a
// field left nil stays as it is.
type SettingsChange struct {
	WatchlistByKind *bool
	// HomeRows changes the switched-off home rows by the rows a device
	// changed, applied to the list the store holds.
	HomeRows *HomeRowsChange
}

// HomeRowsChange are the home rows a device switched off (Add) and on again
// (Remove), ids of HomeRows; no id is in both.
type HomeRowsChange struct {
	Add, Remove []string
}

// GetSettings is userID's settings: the first values for a person who has
// set none, and with no database.
func (s *Store) GetSettings(ctx context.Context, userID string) (Settings, error) {
	if s == nil || s.p == nil || userID == "" {
		return Settings{}, nil
	}
	var out Settings
	err := s.p.QueryRow(ctx,
		`SELECT watchlist_by_kind, home_rows_hidden FROM account_settings WHERE user_id = $1`,
		userID).Scan(&out.WatchlistByKind, &out.HomeRowsHidden)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	return out, nil
}

// ChangeSettings writes change for userID, in one statement, and answers the
// settings as kept after it; a change of nothing reads them. With no
// database nothing is kept, and the answer is the first values. A change,
// one of nothing too, is ErrAccountDeleted once the account's deletion has
// begun (asAccount).
func (s *Store) ChangeSettings(ctx context.Context, userID string, change SettingsChange) (Settings, error) {
	if s == nil || s.p == nil || userID == "" {
		return s.GetSettings(ctx, userID)
	}
	var out Settings
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if change.WatchlistByKind == nil && change.HomeRows == nil {
			err := tx.QueryRow(ctx,
				`SELECT watchlist_by_kind, home_rows_hidden FROM account_settings WHERE user_id = $1`,
				userID).Scan(&out.WatchlistByKind, &out.HomeRowsHidden)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		// A field the change leaves nil (NULL here) stays as it is, or at its
		// first value for a person without a row. The home rows are applied in
		// the same statement to the list the row holds (it is locked by the
		// upsert), so a change from an older copy of the list keeps what
		// another device changed meanwhile: the rows of HomeRows that are in
		// the list or in add, and not in remove, in the order of HomeRows.
		changed, add, remove := change.HomeRows != nil, []string{}, []string{}
		if changed {
			add = append(add, change.HomeRows.Add...)
			remove = append(remove, change.HomeRows.Remove...)
		}
		return tx.QueryRow(ctx,
			`INSERT INTO account_settings (user_id, watchlist_by_kind, home_rows_hidden, updated_at)
			 VALUES ($1, COALESCE($2::boolean, false),
			   (SELECT COALESCE(array_agg(r ORDER BY o), '{}') FROM unnest($6::text[]) WITH ORDINALITY AS u(r, o)
			     WHERE r = ANY($4::text[]) AND NOT r = ANY($5::text[])), now())
			 ON CONFLICT (user_id) DO UPDATE
			   SET watchlist_by_kind = COALESCE($2::boolean, account_settings.watchlist_by_kind),
			       home_rows_hidden  = CASE WHEN $3::boolean THEN
			         (SELECT COALESCE(array_agg(r ORDER BY o), '{}') FROM unnest($6::text[]) WITH ORDINALITY AS u(r, o)
			           WHERE (r = ANY(account_settings.home_rows_hidden) OR r = ANY($4::text[])) AND NOT r = ANY($5::text[]))
			         ELSE account_settings.home_rows_hidden END,
			       updated_at        = now()
			 RETURNING watchlist_by_kind, home_rows_hidden`,
			userID, change.WatchlistByKind, changed, add, remove, HomeRows).Scan(&out.WatchlistByKind, &out.HomeRowsHidden)
	})
	if err != nil {
		return Settings{}, err
	}
	return out, nil
}
