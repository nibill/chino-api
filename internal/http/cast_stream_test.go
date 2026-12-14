package http

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// What chino-stream does with a stream pass, as its tests' fake upstream
// does it (castUpstreamFake): a copy of chino-stream's internal/auth at
// e36d558b (stream.go: Verify, VerifyPass, itemOf, MayServe; auth.go:
// headerPass, withoutCredentials), which can't be imported here (an
// internal package of another module). Only the names are changed.

// streamPass is chino-stream's auth.Pass: a verified pass's user part, and
// the title its item mark holds it to.
type streamPass struct {
	User string
	Item string
	Held bool
}

// mayServe is chino-stream's Pass.MayServe.
func (p streamPass) mayServe(itemID string) bool {
	return !p.Held || p.Item != "" && p.Item == itemID
}

// streamVerify is chino-stream's Signer.Verify with the key key.
func streamVerify(key []byte, token string) (string, error) {
	dot := strings.IndexByte(token, '.')
	if dot < 1 || dot == len(token)-1 {
		return "", errors.New("malformed stream token")
	}
	payload, sig := token[:dot], token[dot+1:]
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	expected := mac.Sum(nil)
	got, decErr := base64.RawURLEncoding.Strict().DecodeString(sig)
	if decErr != nil || !hmac.Equal(expected, got) {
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
	userID := string(body[:pipe])
	expUnix, parseErr := strconv.ParseInt(string(body[pipe+1:]), 10, 64)
	if parseErr != nil {
		return "", errors.New("malformed stream token expiry")
	}
	if time.Now().Unix() > expUnix {
		return "", errors.New("stream token expired")
	}
	return userID, nil
}

// streamVerifyPass is chino-stream's Signer.VerifyPass with the key key.
func streamVerifyPass(key []byte, token string) (streamPass, error) {
	user, err := streamVerify(key, token)
	if err != nil {
		return streamPass{}, err
	}
	item, held := streamItemOf(user)
	return streamPass{User: user, Item: item, Held: held}, nil
}

// streamItemOf is chino-stream's itemOf.
func streamItemOf(user string) (item string, held bool) {
	pieces := strings.Split(user, ";")
	n := 0
	for _, piece := range pieces[1:] {
		name, value, _ := strings.Cut(piece, "=")
		if name != "item" {
			continue
		}
		n++
		item = value
	}
	if n != 1 {
		item = ""
	}
	return item, n > 0
}

// streamHeaderPass is chino-stream's headerPass.
func streamHeaderPass(r *http.Request) (string, bool) {
	const scheme = "Stream"
	h := r.Header.Get("Authorization")
	if len(h) <= len(scheme) || h[len(scheme)] != ' ' || !strings.EqualFold(h[:len(scheme)], scheme) {
		return "", false
	}
	return strings.TrimLeft(h[len(scheme)+1:], " "), true
}

// streamWithoutCredentials is chino-stream's withoutCredentials.
func streamWithoutCredentials(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header.Del("Authorization")
	if r2.URL.RawQuery != "" {
		parts := strings.Split(r2.URL.RawQuery, "&")
		kept := parts[:0]
		for _, kv := range parts {
			k, _, _ := strings.Cut(kv, "=")
			name := k
			if u, err := url.QueryUnescape(k); err == nil {
				name = u
			}
			if name != "stream" && name != "token" {
				kept = append(kept, kv)
			}
		}
		r2.URL.RawQuery = strings.Join(kept, "&")
	}
	return r2
}

// streamKey is the key the tests' chino-api signs with (signingKey).
func streamKey() []byte {
	k, err := base64.StdEncoding.DecodeString(signingKey)
	if err != nil {
		panic(err)
	}
	return k
}

// streamTitleOf is the title a request of chino-stream's names, as its
// routes do: {itemId} of /api/play/{itemId}/…, the title of a subtitle or a
// font (the fakes' ids are sub-, pgs- or font- and the title's), "" for
// none.
func streamTitleOf(path string) string {
	rest, ok := strings.CutPrefix(path, "/api/play/")
	if !ok {
		return ""
	}
	first, after, _ := strings.Cut(rest, "/")
	if first == "subs" || first == "fonts" {
		id, _, _ := strings.Cut(after, ".")
		for _, p := range []string{"sub-", "pgs-", "font-"} {
			id = strings.TrimPrefix(id, p)
		}
		return id
	}
	return first
}
