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
	// castKept is how long a used or late pass, and an ended session, is
	// kept: a pass brought again within it is told used or late, not
	// unknown.
	castKept = 24 * time.Hour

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
)

// CastGrant is what a cast pass, and the session made of it, opens: the
// title, the episodes of its file (which a position of it is written for),
// its subtitles and fonts by id, the sender's rights as a stream pass's
// marks (auth.PassMarks), and the answers the session is served of the
// title, as JSON (Answers, read with CastAnswers).
type CastGrant struct {
	ItemID      string
	FileIDs     []string
	SubtitleIDs []string
	FontIDs     []string
	Marks       string
	Answers     []byte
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

// castLock serialises the cast passes made for userID within tx.
const castLock = `SELECT pg_advisory_xact_lock(hashtextextended('cast:' || $1, 0))`

// MintCastPass makes a cast pass of userID's for what g opens, and says
// when it runs out. ErrCastPassLimit where the account made
// CastPassesPerMinute within the last minute; ErrAccountDeleted once its
// deletion has begun (asAccount). The account's passes and sessions past
// castKept are dropped with it.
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
		if _, err := tx.Exec(ctx, castLock, userID); err != nil {
			return err
		}
		kept := castKept.Seconds()
		if _, err := tx.Exec(ctx,
			`DELETE FROM cast_passes WHERE user_id = $1 AND created_at < now() - $2 * interval '1 second'`, userID, kept); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM cast_sessions WHERE user_id = $1
			   AND (expires_at < now() - $2 * interval '1 second' OR ended_at < now() - $2 * interval '1 second')`, userID, kept); err != nil {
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
		return tx.QueryRow(ctx,
			`INSERT INTO cast_passes (pass_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, answers)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			 RETURNING now() + $9 * interval '1 second'`,
			hash, userID, g.ItemID, nonNil(g.FileIDs), nonNil(g.SubtitleIDs), nonNil(g.FontIDs), g.Marks, g.Answers,
			CastPassTTL.Seconds()).Scan(&expires)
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
		`SELECT pass_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks
		 FROM cast_passes WHERE pass_hash = $1`, hash).
		Scan(&kept, &p.UserID, &p.ItemID, &p.FileIDs, &p.SubtitleIDs, &p.FontIDs, &p.Marks)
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
// bring it at once one gets the session and the other ErrCastPassUsed. It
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
		err := tx.QueryRow(ctx,
			`UPDATE cast_passes SET used_at = now()
			 WHERE pass_hash = $1 AND user_id = $2 AND used_at IS NULL
			   AND created_at >= now() - $3 * interval '1 second'
			 RETURNING item_id, file_ids, subtitle_ids, font_ids, marks, answers`,
			hash, userID, CastPassTTL.Seconds()).
			Scan(&sess.ItemID, &sess.FileIDs, &sess.SubtitleIDs, &sess.FontIDs, &sess.Marks, &sess.Answers)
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
		return tx.QueryRow(ctx,
			`INSERT INTO cast_sessions (session_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, answers, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + $9 * interval '1 second')
			 RETURNING id, expires_at::timestamptz`,
			sessionHash, userID, sess.ItemID, sess.FileIDs, sess.SubtitleIDs, sess.FontIDs, sess.Marks, sess.Answers,
			CastSessionTTL.Seconds()).Scan(&sess.ID, &sess.ExpiresAt)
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
		`SELECT session_hash, id, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, expires_at::timestamptz
		 FROM cast_sessions
		 WHERE session_hash = $1 AND ended_at IS NULL AND expires_at > now()`, hash).
		Scan(&kept, &c.ID, &c.UserID, &c.ItemID, &c.FileIDs, &c.SubtitleIDs, &c.FontIDs, &c.Marks, &c.ExpiresAt)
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
// MintCastPass kept them.
func (s *Store) CastAnswers(ctx context.Context, id int64) ([]byte, error) {
	if s == nil || s.p == nil {
		return nil, ErrCastNoDatabase
	}
	var answers []byte
	err := s.p.QueryRow(ctx, `SELECT answers FROM cast_sessions WHERE id = $1`, id).Scan(&answers)
	return answers, err
}

// EndCastSession ends the session id: its value opens nothing after it.
func (s *Store) EndCastSession(ctx context.Context, id int64) error {
	if s == nil || s.p == nil {
		return ErrCastNoDatabase
	}
	_, err := s.p.Exec(ctx, `UPDATE cast_sessions SET ended_at = now() WHERE id = $1 AND ended_at IS NULL`, id)
	return err
}

// nonNil is ids, an empty list for none: the columns hold no NULL.
func nonNil(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}
