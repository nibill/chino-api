package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Casting (14.C5): the sender's phone asks for a cast pass for one title, a
// value good once and within CastPassTTL; the TV app brings it and gets a
// cast session of the sender's for that title alone, good until it is ended
// and CastSessionTTL at most. Each value is 32 random bytes, base64url, after
// a prefix that says what it is (castPassPrefix, castSessionPrefix), so that
// a log's redaction and a secret scanner know it. The database keeps the
// SHA-256 of each, never the value: a value of 256 random bits needs no slow
// hash, and a row found by its hash is compared again, in constant time.
// The times are the database's.

const (
	// CastPassTTL is how long a cast pass may be brought after it was made.
	CastPassTTL = 60 * time.Second
	// CastSessionTTL is how long a cast session lasts at most.
	CastSessionTTL = 6 * time.Hour
	// CastPassesPerMinute is how many cast passes an account gets within a
	// minute: more is ErrCastPassLimit.
	CastPassesPerMinute = 10
	// CastSessionsLive is how many cast sessions an account has that have
	// not ended: a pass traded beyond them ends the oldest.
	CastSessionsLive = 4
	// CastKept is how long a pass and a session are kept after they were
	// made (SweepCast): a pass brought again within it is told used or late,
	// not unknown.
	CastKept = 24 * time.Hour
	// CastSweepEvery is how often SweepCast runs, besides at the start.
	CastSweepEvery = time.Hour

	castPassPrefix    = "cpass_"
	castSessionPrefix = "csess_"
)

var (
	// ErrCastPassUnknown: no pass of this value was made (or it is past
	// castKept).
	ErrCastPassUnknown = errors.New("cast pass unknown")
	// ErrCastPassUsed: the pass was brought before.
	ErrCastPassUsed = errors.New("cast pass used")
	// ErrCastPassExpired: the pass is older than CastPassTTL.
	ErrCastPassExpired = errors.New("cast pass expired")
	// ErrCastPassLimit: the account made CastPassesPerMinute passes within
	// the last minute.
	ErrCastPassLimit = errors.New("too many cast passes")
	// ErrCastNoDatabase: casting keeps its passes and sessions in the
	// database, and there is none.
	ErrCastNoDatabase = errors.New("casting needs the database")
	// ErrCastSessionGone: the session ended or ran out.
	ErrCastSessionGone = errors.New("cast session gone")
)

// CastGrant is what a cast pass, and the session made of it, opens: the
// title, the episodes of its file (which a position of it is written for),
// its subtitles and fonts by id, those of its subtitles that are bitmaps
// (BitmapSubtitleIDs, of SubtitleIDs), the sender's rights as a stream pass's
// marks (auth.PassMarks), and the answers the session is served of the
// title, as JSON (Answers, read with CastAnswers).
type CastGrant struct {
	ItemID      string
	FileIDs     []string
	SubtitleIDs []string
	FontIDs     []string
	// BitmapSubtitleIDs are the subtitles of SubtitleIDs whose format the
	// catalog recorded as a bitmap's when the pass was made.
	BitmapSubtitleIDs []string
	Marks             string
	Answers           []byte
}

// CastPass is a pass as CastPassOf finds it: whose it is and what it
// opens, the answers left out.
type CastPass struct {
	UserID string
	CastGrant
}

// CastSession is a session that has not ended: its number, whose it is,
// what it opens (the answers left out) and when it ends at the latest.
type CastSession struct {
	ID     int64
	UserID string
	CastGrant
	ExpiresAt time.Time
}

// newCastSecret is a new value after prefix, and its hash.
func newCastSecret(prefix string) (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	v := prefix + base64.RawURLEncoding.EncodeToString(b)
	return v, castHash(v), nil
}

// castHash is what a pass or a session is kept by.
func castHash(v string) []byte {
	h := sha256.Sum256([]byte(v))
	return h[:]
}

// castLock serialises, within a transaction, what is made and ended of
// userID's casts: the passes counted against CastPassesPerMinute, the
// sessions against CastSessionsLive.
const castLock = `SELECT pg_advisory_xact_lock(hashtextextended('cast:' || $1, 0))`

// castRoom is ErrCastPassLimit where userID made CastPassesPerMinute passes
// within the last minute, in tx, under castLock.
func castRoom(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, castLock, userID); err != nil {
		return err
	}
	var recent int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM cast_passes WHERE user_id = $1 AND created_at > now() - interval '1 minute'`,
		userID).Scan(&recent); err != nil {
		return err
	}
	if recent >= CastPassesPerMinute {
		return ErrCastPassLimit
	}
	return nil
}

// CastPassRoom is ErrCastPassLimit where userID made CastPassesPerMinute
// passes within the last minute, ErrAccountDeleted once its deletion has
// begun: what a mint asks before the work of one, so that a request past the
// limit costs one query. MintCastPass counts again when it makes the pass.
func (s *Store) CastPassRoom(ctx context.Context, userID string) error {
	if s == nil || s.p == nil {
		return ErrCastNoDatabase
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error { return castRoom(ctx, tx, userID) })
}

// MintCastPass makes a cast pass of userID's for what g opens, and says
// when it runs out. ErrCastPassLimit where the account made
// CastPassesPerMinute within the last minute, counted under castLock;
// ErrAccountDeleted once its deletion has begun (asAccount).
func (s *Store) MintCastPass(ctx context.Context, userID string, g CastGrant) (string, time.Time, error) {
	if s == nil || s.p == nil {
		return "", time.Time{}, ErrCastNoDatabase
	}
	pass, hash, err := newCastSecret(castPassPrefix)
	if err != nil {
		return "", time.Time{}, err
	}
	var expires time.Time
	err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := castRoom(ctx, tx, userID); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO cast_passes (pass_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, answers, bitmap_subtitle_ids)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $10)
			 RETURNING now() + $9 * interval '1 second'`,
			hash, userID, g.ItemID, nonNil(g.FileIDs), nonNil(g.SubtitleIDs), nonNil(g.FontIDs), g.Marks, g.Answers,
			CastPassTTL.Seconds(), nonNil(g.BitmapSubtitleIDs)).Scan(&expires)
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return pass, expires, nil
}

// CastPassOf is the pass of the value pass, used or not, late or not:
// whose it is and what it opens, for the checks a trade makes before it
// (the title's cap); ErrCastPassUnknown where there is none. Whether it may
// still be used is TradeCastPass's to say, in the statement that uses it.
func (s *Store) CastPassOf(ctx context.Context, pass string) (*CastPass, error) {
	if s == nil || s.p == nil {
		return nil, ErrCastNoDatabase
	}
	hash := castHash(pass)
	var (
		kept []byte
		p    CastPass
	)
	err := s.p.QueryRow(ctx,
		`SELECT pass_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, bitmap_subtitle_ids, marks
		 FROM cast_passes WHERE pass_hash = $1`, hash).
		Scan(&kept, &p.UserID, &p.ItemID, &p.FileIDs, &p.SubtitleIDs, &p.FontIDs, &p.BitmapSubtitleIDs, &p.Marks)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && subtle.ConstantTimeCompare(kept, hash) != 1 {
		return nil, ErrCastPassUnknown
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// TradeCastPass uses the pass of the value pass, userID's, and makes the
// session of it, in one transaction: the pass is used by one statement that
// takes it only where it is unused and within CastPassTTL, so of two that
// bring it at once one gets the session and the other ErrCastPassUsed. The
// pass's answers go with it to the session; where the account then has more
// than CastSessionsLive sessions that have not ended, its oldest end. It
// answers the session's value and the session. ErrCastPassUsed,
// ErrCastPassExpired or ErrCastPassUnknown where the pass is not to be used
// (any more); ErrAccountDeleted once the account's deletion has begun.
func (s *Store) TradeCastPass(ctx context.Context, userID, pass string) (string, *CastSession, error) {
	if s == nil || s.p == nil {
		return "", nil, ErrCastNoDatabase
	}
	value, sessionHash, err := newCastSecret(castSessionPrefix)
	if err != nil {
		return "", nil, err
	}
	hash := castHash(pass)
	sess := &CastSession{UserID: userID}
	err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, castLock, userID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx,
			`UPDATE cast_passes SET used_at = now()
			 WHERE pass_hash = $1 AND user_id = $2 AND used_at IS NULL
			   AND created_at >= now() - $3 * interval '1 second'
			 RETURNING item_id, file_ids, subtitle_ids, font_ids, bitmap_subtitle_ids, marks, answers`,
			hash, userID, CastPassTTL.Seconds()).
			Scan(&sess.ItemID, &sess.FileIDs, &sess.SubtitleIDs, &sess.FontIDs, &sess.BitmapSubtitleIDs, &sess.Marks, &sess.Answers)
		if errors.Is(err, pgx.ErrNoRows) {
			// Used meanwhile, late meanwhile, or none of userID's.
			var used bool
			err := tx.QueryRow(ctx, `SELECT used_at IS NOT NULL FROM cast_passes WHERE pass_hash = $1 AND user_id = $2`,
				hash, userID).Scan(&used)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return ErrCastPassUnknown
			case err != nil:
				return err
			case used:
				return ErrCastPassUsed
			}
			return ErrCastPassExpired
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO cast_sessions (session_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, answers, expires_at, bitmap_subtitle_ids)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + $9 * interval '1 second', $10)
			 RETURNING id, expires_at::timestamptz`,
			sessionHash, userID, sess.ItemID, sess.FileIDs, sess.SubtitleIDs, sess.FontIDs, sess.Marks, sess.Answers,
			CastSessionTTL.Seconds(), sess.BitmapSubtitleIDs).Scan(&sess.ID, &sess.ExpiresAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE cast_passes SET answers = NULL WHERE pass_hash = $1`, hash); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`UPDATE cast_sessions SET ended_at = now(), answers = NULL
			 WHERE id IN (SELECT id FROM cast_sessions
			              WHERE user_id = $1 AND ended_at IS NULL AND expires_at > now()
			              ORDER BY id DESC OFFSET $2)`,
			userID, CastSessionsLive)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	sess.Answers = nil
	return value, sess, nil
}

// CastSessionOf is the session of the value session where it has not ended
// and has not run out; nil where there is none such.
func (s *Store) CastSessionOf(ctx context.Context, session string) (*CastSession, error) {
	if s == nil || s.p == nil {
		return nil, ErrCastNoDatabase
	}
	hash := castHash(session)
	var (
		kept []byte
		c    CastSession
	)
	err := s.p.QueryRow(ctx,
		`SELECT session_hash, id, user_id, item_id, file_ids, subtitle_ids, font_ids, bitmap_subtitle_ids, marks, expires_at::timestamptz
		 FROM cast_sessions
		 WHERE session_hash = $1 AND ended_at IS NULL AND expires_at > now()`, hash).
		Scan(&kept, &c.ID, &c.UserID, &c.ItemID, &c.FileIDs, &c.SubtitleIDs, &c.FontIDs, &c.BitmapSubtitleIDs, &c.Marks, &c.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(kept, hash) != 1 {
		return nil, nil
	}
	return &c, nil
}

// CastAnswers are the answers the session id is served of its title, as
// MintCastPass kept them; ErrCastSessionGone once it ended or ran out.
func (s *Store) CastAnswers(ctx context.Context, id int64) ([]byte, error) {
	if s == nil || s.p == nil {
		return nil, ErrCastNoDatabase
	}
	var answers []byte
	err := s.p.QueryRow(ctx,
		`SELECT answers FROM cast_sessions WHERE id = $1 AND ended_at IS NULL AND expires_at > now()`, id).Scan(&answers)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && answers == nil {
		return nil, ErrCastSessionGone
	}
	return answers, err
}

// EndCastSession ends the session id: its value opens nothing after it.
func (s *Store) EndCastSession(ctx context.Context, id int64) error {
	if s == nil || s.p == nil {
		return ErrCastNoDatabase
	}
	_, err := s.p.Exec(ctx, `UPDATE cast_sessions SET ended_at = now(), answers = NULL WHERE id = $1 AND ended_at IS NULL`, id)
	return err
}

// EndCastSessions ends the sessions of userID's that have not ended, those
// of the title itemID alone where it is not "", and uses up the passes of
// the same that have not been traded, so that none is traded after it. It
// answers how many sessions it ended. ErrAccountDeleted once the account's
// deletion has begun.
func (s *Store) EndCastSessions(ctx context.Context, userID, itemID string) (int64, error) {
	if s == nil || s.p == nil {
		return 0, ErrCastNoDatabase
	}
	var ended int64
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, castLock, userID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`UPDATE cast_sessions SET ended_at = now(), answers = NULL
			 WHERE user_id = $1 AND ended_at IS NULL AND ($2 = '' OR item_id = $2)`, userID, itemID)
		if err != nil {
			return err
		}
		ended = tag.RowsAffected()
		_, err = tx.Exec(ctx,
			`UPDATE cast_passes SET used_at = now(), answers = NULL
			 WHERE user_id = $1 AND used_at IS NULL AND ($2 = '' OR item_id = $2)`, userID, itemID)
		return err
	})
	return ended, err
}

// SweepCast deletes the passes and the sessions made more than CastKept
// ago, of every account, and drops the answers of the passes that are late
// and of the sessions that ran out (a used pass's and an ended session's
// went when it was used or ended). It answers how many rows it deleted.
// Run at the start and every CastSweepEvery (cmd/server).
func (s *Store) SweepCast(ctx context.Context) (int64, error) {
	if s == nil || s.p == nil {
		return 0, ErrCastNoDatabase
	}
	kept, ttl := CastKept.Seconds(), CastPassTTL.Seconds()
	var deleted int64
	for _, q := range []string{
		`DELETE FROM cast_passes WHERE created_at < now() - $1 * interval '1 second'`,
		`DELETE FROM cast_sessions WHERE created_at < now() - $1 * interval '1 second'`,
	} {
		tag, err := s.p.Exec(ctx, q, kept)
		if err != nil {
			return deleted, err
		}
		deleted += tag.RowsAffected()
	}
	if _, err := s.p.Exec(ctx,
		`UPDATE cast_passes SET answers = NULL
		 WHERE answers IS NOT NULL AND (used_at IS NOT NULL OR created_at < now() - $1 * interval '1 second')`, ttl); err != nil {
		return deleted, err
	}
	if _, err := s.p.Exec(ctx,
		`UPDATE cast_sessions SET answers = NULL
		 WHERE answers IS NOT NULL AND (ended_at IS NOT NULL OR expires_at <= now())`); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// nonNil is ids, an empty list for none: the columns hold no NULL.
func nonNil(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}
