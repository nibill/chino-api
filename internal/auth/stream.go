package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Signer mints and verifies short-lived signed stream tokens. These
// stand in for the OIDC access token on long-lived <video src> URLs:
// the OIDC token rotates every ~5 min via silent renew, which would
// otherwise change the play URL on every rotation, swap <video src>,
// close the HTTP connection, and kill the in-flight ffmpeg transcode.
// A stream token sticks around for hours so the URL stays stable
// across renewals.
//
// Token format (URL-safe; opaque to clients):
//
//	base64url(userID|expUnix) "." base64url(HMAC-SHA256(payload, key))
//
// Bound to a user, not to a specific item. The blast radius if a token
// leaks is "attacker can stream this user's media for the remaining
// TTL" — the same scope as a leaked OIDC access token, just with a
// longer expiry. Restricted server-side via StreamMiddleware to the media
// and artwork routes, the /events stream and the /play/events beacon, so
// it can't be used to poke at /me/* endpoints.
type Signer struct {
	key []byte
}

// NewSigner returns a Signer using the provided key, or generates a
// random 32-byte key when keyB64 is empty. A generated key is logged
// (without the value) as a warning: every process restart invalidates
// all in-flight tokens (mid-stream playbacks will need to re-mint).
// For production set STREAM_SIGNING_KEY to a stable base64 secret.
func NewSigner(keyB64 string) (*Signer, error) {
	if keyB64 == "" {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate stream key: %w", err)
		}
		slog.Warn("STREAM_SIGNING_KEY unset; generated ephemeral key (tokens invalidate on restart)")
		return &Signer{key: key}, nil
	}
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return nil, fmt.Errorf("decode STREAM_SIGNING_KEY (must be base64): %w", err)
	}
	if len(key) < 16 {
		return nil, errors.New("STREAM_SIGNING_KEY must be at least 16 bytes (base64-decoded)")
	}
	return &Signer{key: key}, nil
}

// ErrPassSubject refuses a stream token for a subject that holds a ";" or a
// "|", or is longer than MaxSubject: a ";" would read back as a mark, the
// account another one, a "|" ends the user part, and a longer one is no
// OpenID Connect subject, past what the pass's length is bounded by. No
// token is minted for it.
var ErrPassSubject = errors.New("no stream token for a subject that holds a ; or a |, or is longer than 255 bytes")

// ErrPassLibraries refuses a stream token for a person whose right libraries
// names more than MaxPassLibraries libraries. A pass with some of them left
// out would hide titles without a word, so none is minted: an admin narrows
// the person's libraries.
var ErrPassLibraries = errors.New("no stream token for a person with more libraries than a pass holds")

// The bounds of a stream pass. It travels in the ?stream= query of every
// segment request, so it is kept within what proxies and players keep of an
// address: it names at most MaxPassLibraries libraries, and its whole length
// is at most MaxPassLength bytes.
const (
	// MaxPassLibraries is how many libraries a pass names at most. The
	// catalog keeps at most 50.
	MaxPassLibraries = 64
	// MaxSubject is the longest subject a pass is minted for, in bytes, as
	// OpenID Connect allows 255 characters of ASCII.
	MaxSubject = 255
	// maxLibraryID is the longest library id (libraryID).
	maxLibraryID = 32
	// maxDigits is the most digits of a number a mark or the expiry holds:
	// an int64's.
	maxDigits = 19
	// maxUserPart is the longest user part: the subject, the libraries'
	// mark with MaxPassLibraries ids of maxLibraryID and the commas between
	// them, the height's mark and the cap's.
	maxUserPart = MaxSubject +
		len(librariesMark) + MaxPassLibraries*maxLibraryID + MaxPassLibraries - 1 +
		len(maxHeightMark) + maxDigits + len(streamCapMark) + maxDigits
	// maxPayload is the longest payload: the user part, "|" and the expiry.
	maxPayload = maxUserPart + 1 + maxDigits
	// MaxPassLength is the longest pass, in bytes: the payload in base64url
	// without padding, ".", and the MAC's 32 bytes the same way (43): 3,323
	// bytes.
	MaxPassLength = (maxPayload*4+2)/3 + 1 + (32*4+2)/3
)

// Mint returns a signed token for userID valid until exp; ErrPassSubject for
// a subject that holds a ";" or a "|", or is longer than MaxSubject.
func (s *Signer) Mint(userID string, ttl time.Duration) (token string, exp time.Time, err error) {
	return s.MintPass(userID, Rights{}, ttl)
}

// MintCapped returns a signed token for userID, a viewer capped at maxRating
// (the max_rating claim of its access token), valid until exp: the cap rides
// in the token's user part, "<userID>;max_rating=<age>", signed with the rest,
// so a request the token authorizes holds its viewer to the cap.
// ErrPassSubject as Mint.
func (s *Signer) MintCapped(userID string, maxRating int, ttl time.Duration) (token string, exp time.Time, err error) {
	return s.MintPass(userID, Rights{MaxRating: &maxRating}, ttl)
}

// MintPass returns a signed token for userID, a person with the rights r (as
// their bearer says them), valid until exp: the user part is userID and a
// mark for each of the libraries, the height and the cap the person has
// (passMarks), signed with the rest, so a
// request the token authorizes holds its person to them. A person without
// rights gets the token Mint makes. A subject that holds a ";" would read
// back as a shorter one with marks of its own, "x;libraries=kids" as the
// account x, and one that holds a "|" ends the user part where the
// verifiers look for the expiry: for either, and for one longer than
// MaxSubject, it is ErrPassSubject, and no token. Libraries are named once
// each; more than MaxPassLibraries are ErrPassLibraries, and no token. So no
// pass is longer than MaxPassLength.
func (s *Signer) MintPass(userID string, r Rights, ttl time.Duration) (token string, exp time.Time, err error) {
	user, err := passUser(userID, r)
	if err != nil {
		return "", time.Time{}, err
	}
	token, exp = s.mint(user, ttl)
	return token, exp, nil
}

// passUser is the user part of a pass of userID, a person with the rights r:
// userID and the marks of r, or the error MintPass refuses it with.
func passUser(userID string, r Rights) (string, error) {
	if strings.ContainsAny(userID, ";|") || len(userID) > MaxSubject {
		return "", ErrPassSubject
	}
	if r.Libraries != nil {
		ids := make([]string, 0, len(r.Libraries))
		for _, id := range r.Libraries {
			if !libraryID.MatchString(id) {
				return "", errors.New("no stream token for a library id that is none")
			}
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) > MaxPassLibraries {
			return "", ErrPassLibraries
		}
		r.Libraries = ids
	}
	return userID + passMarks(r), nil
}

func (s *Signer) mint(userID string, ttl time.Duration) (token string, exp time.Time) {
	exp = time.Now().Add(ttl)
	return s.mintUntil(userID, exp), exp
}

// mintUntil is the pass of the user part userID that runs out at exp, to the
// second.
func (s *Signer) mintUntil(userID string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString(
		[]byte(userID + "|" + strconv.FormatInt(exp.Unix(), 10)))
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

// Verify checks the token's signature and expiry, returning the
// embedded userID, without the cap a capped viewer's token carries.
// Constant-time signature comparison protects against timing oracles.
func (s *Signer) Verify(token string) (userID string, err error) {
	userID, _, err = s.VerifyCapped(token)
	return userID, err
}

// VerifyCapped is Verify with the rating cap the token carries: the age of a
// token MintCapped minted, nil for one Mint minted (an uncapped viewer's, and
// every token older than the caps).
func (s *Signer) VerifyCapped(token string) (userID string, maxRating *int, err error) {
	userID, r, err := s.VerifyPass(token)
	return userID, r.MaxRating, err
}

// VerifyPass is Verify with the rights the token's marks carry: those
// MintPass put in it, none for a token Mint minted. It carries no downloads
// and no streams: the rights say they are a pass's (FromPass), with
// downloads off and one stream, the strictest values, so that nothing reads
// either from a pass as a limit it does not have.
func (s *Signer) VerifyPass(token string) (userID string, r Rights, err error) {
	userID, err = s.verify(token)
	if err != nil {
		return "", Rights{}, err
	}
	userID, r = splitMarks(userID)
	// No pass is minted for an account's id that holds a ";": one that is
	// left with one after its marks is a cast session's upstream pass
	// (MintCast), or of a mark this chino-api does not know, and opens
	// nothing here.
	if strings.ContainsRune(userID, ';') {
		return "", Rights{}, errors.New("a pass that is not a stream pass")
	}
	one := 1
	r.FromPass, r.NoDownloads, r.MaxStreams = true, true, &one
	return userID, r, nil
}

func (s *Signer) verify(token string) (userID string, err error) {
	dot := strings.IndexByte(token, '.')
	if dot < 1 || dot == len(token)-1 {
		return "", errors.New("malformed stream token")
	}
	payload, sig := token[:dot], token[dot+1:]

	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	expected := mac.Sum(nil)
	// Read strictly: the last character of a 32-byte MAC carries two bits the
	// MAC has none of, which a lenient decoder ignores, so four spellings of
	// one MAC would verify. Only the one Mint writes (those bits zero) does.
	got, decErr := base64.RawURLEncoding.Strict().DecodeString(sig)
	if decErr != nil {
		return "", errors.New("malformed stream token signature")
	}
	if !hmac.Equal(expected, got) {
		return "", errors.New("invalid stream token signature")
	}

	body, decErr := base64.RawURLEncoding.DecodeString(payload)
	if decErr != nil {
		return "", errors.New("malformed stream token payload")
	}
	pipe := strings.IndexByte(string(body), '|')
	if pipe < 1 {
		return "", errors.New("malformed stream token payload (no separator)")
	}
	userID = string(body[:pipe])
	expUnix, parseErr := strconv.ParseInt(string(body[pipe+1:]), 10, 64)
	if parseErr != nil {
		return "", errors.New("malformed stream token expiry")
	}
	if time.Now().Unix() > expUnix {
		return "", errors.New("stream token expired")
	}
	return userID, nil
}
