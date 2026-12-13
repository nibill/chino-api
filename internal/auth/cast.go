package auth

import (
	"context"
	"strconv"
	"time"
)

// A cast session (14.C5) is a session of the sender's for one title, which a
// TV app gets for a cast pass. It is not a sign-in: its credential is
// checked by the store, not here. What it opens is the request's person (the
// sender), the sender's rights as a stream pass carries them, and nothing of
// a bearer's: no roles, no name, no sign-in time.

// castMark marks the user part of an upstream pass, the stream pass
// chino-api hands chino-stream and katalog-manager for a cast session's
// media request: ;cast= and the session's number, right after the account's
// id, before the rights' marks, so that every reader of the marks from the
// end reads the rights as for any pass. chino-api itself takes no pass whose
// account's id holds a ";" (VerifyPass): an upstream pass, which a client
// must never see, opens nothing on chino-api's routes.
const castMark = ";cast="

// MintCast is the upstream pass of the cast session id of userID, a person
// with the rights r, good until exp: the same value for every exp, so that
// the requests of a session within one window of chino-api's
// (internal/http, castPassUntil) go upstream with one pass. ErrPassSubject
// as MintPass.
func (s *Signer) MintCast(userID string, id int64, r Rights, exp time.Time) (string, error) {
	user, err := passUser(userID, r)
	if err != nil {
		return "", err
	}
	return s.mintUntil(userID+castMark+strconv.FormatInt(id, 10)+user[len(userID):], exp), nil
}

// PassMarks are the marks a stream pass of a person with the rights r
// carries, as a cast session keeps them; RightsOfMarks reads them back.
func PassMarks(r Rights) string { return passMarks(r) }

// RightsOfMarks are the rights the marks a cast session keeps (PassMarks)
// carry, as a stream pass's: from a pass, with no downloads and one stream.
func RightsOfMarks(marks string) Rights {
	_, r := splitMarks("x" + marks)
	one := 1
	r.FromPass, r.NoDownloads, r.MaxStreams = true, true, &one
	return r
}

// WithCast is ctx for a request of a cast session of userID's, a person
// with the rights r: the request's person is the sender, held to the
// sender's rights.
func WithCast(ctx context.Context, userID string, r Rights) context.Context {
	ctx = context.WithValue(ctx, subjectKey, userID)
	return withRights(ctx, r)
}
