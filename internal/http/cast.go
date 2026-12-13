package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/store"
)

// Casting to the TV app (14.C5). The sender's phone, signed in, asks for a
// cast pass for one title (postCastPass); the TV app, with nobody signed in
// on it, brings the pass and gets a cast session of the sender's
// (postCastSession), which it sends in every request after as
// "Authorization: Cast <session>", to the routes under /api/v1/cast and to
// none other. Neither value goes in a URL: the pass in a body, the session in
// a header.
//
// What a session opens is the routes registered under /api/v1/cast
// (castRoutes) and nothing else, each held to the session's title: its
// details, subtitles and segments as the sender was answered them when the
// pass was made, its artwork and streams, its subtitles and fonts, the
// sender's resume point, the sender's position written back (for every
// episode of the title's file, by the rules of a write of the sender's own)
// and the playback events. Another title, the sender's lists, /me, the other
// episodes of a series and the title's extras are not under /api/v1/cast.
// The sender's rights hold as a stream pass carries them: the age-rating cap
// (the title gate on every route of the session, as for the sender), the
// libraries and the height.
//
// chino-stream and katalog-manager know no session: a media request of the
// session goes to them with an upstream pass of chino-api's (castUpstream,
// auth.Signer.MintCast), in its ?stream= as they take it, never the TV's,
// good for minutes (castPassUntil), not for the session. chino-stream copies
// that query into every address of a playlist it serves, so the answer is
// cleaned of the pass before it goes to the TV (castWriter), and an answer
// that can't be cleaned whole is not passed on: the TV never holds a
// credential that opens more than its title.

// The codes of the cast routes' refusals (ADR-0023, part 4): what a TV app
// shows, and hands the sender's phone to show under "details" (section
// 14.5).
var (
	castPassMissing  = codeAnswer{Error: "cast_pass_missing", Detail: "the request brings no cast pass"}
	castPassUnknown  = codeAnswer{Error: "cast_pass_unknown", Detail: "the server made no such cast pass"}
	castPassUsed     = codeAnswer{Error: "cast_pass_used", Detail: "the cast pass was used before"}
	castPassExpired  = codeAnswer{Error: "cast_pass_expired", Detail: "the cast pass is older than 60 seconds"}
	castNotAllowed   = codeAnswer{Error: "title_not_allowed", Detail: "the sender's account may not play this title"}
	castPassLimit    = codeAnswer{Error: "cast_pass_limit", Detail: "this account asked for too many cast passes within a minute"}
	castPassAccount  = codeAnswer{Error: "cast_pass_account", Detail: "this account can't cast: its rights can't be carried by a pass"}
	castUnavailable  = codeAnswer{Error: "cast_unavailable", Detail: "this server keeps no cast sessions: it runs without a database"}
	castNoSession    = codeAnswer{Error: "cast_session_missing", Detail: "the request brings no cast session (Authorization: Cast <session>)"}
	castBadSession   = codeAnswer{Error: "cast_session_invalid", Detail: "the cast session ended, ran out or was never made"}
	castOtherTitle   = codeAnswer{Error: "cast_other_title", Detail: "the cast session is for another title"}
	castCatalogGone  = codeAnswer{Error: "catalog_unavailable", Detail: catalogDetail}
	castBadPassBody  = codeAnswer{Error: "cast_pass_missing", Detail: "the body is no JSON object with a cast_pass"}
	castLimitRetryIn = "60"
)

// castScheme is the scheme of the Authorization header that carries a cast
// session.
const castScheme = "Cast "

// castCtxKey is the context key of the request's cast session.
type castCtxKey struct{}

// castFrom is the cast session of the request ctx is of; nil for one of
// none.
func castFrom(ctx context.Context) *store.CastSession {
	c, _ := ctx.Value(castCtxKey{}).(*store.CastSession)
	return c
}

// castAnswers are the answers a cast session is served of its title, kept
// with its pass (store.CastGrant.Answers): the detail, the subtitles and the
// segments, each as its route answers it, their addresses those under
// /api/v1/cast.
type castAnswers struct {
	Detail    json.RawMessage `json:"detail"`
	Subtitles json.RawMessage `json:"subtitles"`
	Segments  json.RawMessage `json:"segments"`
}

// castPath is the address under /api/v1/cast of path, an address under
// /api/v1 of chino-api's; path itself where it is none.
func castPath(path string) string {
	if rest, ok := strings.CutPrefix(path, "/api/v1/"); ok {
		return "/api/v1/cast/" + rest
	}
	return path
}

// postCastPass -> POST /api/v1/me/items/{id}/cast-pass: a cast pass of the
// signed-in sender's for the title id, good once and for
// store.CastPassTTL. The title is the sender's to play, asked of the
// catalog with the sender's bearer; what the TV is served of it is asked
// now and kept with the pass. 201 {cast_pass, item_id, expires_at}; 404 for
// a title there is not or the sender's cap does not allow, one answer for
// both, as on every route of one title (the title gate, router.go); 429
// cast_pass_limit past
// store.CastPassesPerMinute a minute; 403 cast_pass_account for an account
// whose rights a pass can't carry; 401 account_deleted; 503
// cast_unavailable without a database.
func postCastPass(st *store.Store, kc, streamKC *katalog.Client, signer *auth.Signer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if st == nil {
			writeJSON(w, http.StatusServiceUnavailable, castUnavailable)
			return
		}
		id := chi.URLParam(r, "id")
		rights := auth.RightsFromContext(r.Context())
		// A pass whose rights the upstream pass can't carry is refused now,
		// not at the TV.
		if _, err := signer.MintCast(userID, 0, rights, time.Now()); err != nil {
			slog.Warn("cast pass: none is made for an account whose rights a pass can't carry", "sub", logline.Quote(userID))
			writeJSON(w, http.StatusForbidden, castPassAccount)
			return
		}
		// Past the limit, before the catalog and chino-stream are asked
		// anything: one query.
		if err := st.CastPassRoom(r.Context(), userID); err != nil {
			castMintRefused(w, r, err)
			return
		}
		bearer := bearerFrom(r)
		it, err := kc.GetItemDetail(r.Context(), bearer, id)
		if err != nil {
			catalogFailedCode(w, r, err)
			return
		}
		if it == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		segs, err := segmentsOf(r.Context(), kc, streamKC, bearer, id)
		if err != nil {
			catalogFailedCode(w, r, err)
			return
		}
		if segs == nil {
			segs = []katalog.Segment{}
		}
		stampWatched(r.Context(), st, userID, []*katalog.Item{it})
		grant, err := castGrantOf(it, segs, fileOf(r, st, kc, userID, id), auth.PassMarks(rights))
		if err != nil {
			logError(r, "the cast pass's answers", err)
			http.Error(w, "no cast pass", http.StatusInternalServerError)
			return
		}
		pass, exp, err := st.MintCastPass(r.Context(), userID, grant)
		if err != nil {
			castMintRefused(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"cast_pass":  pass,
			"item_id":    id,
			"expires_at": exp.UTC().Format(time.RFC3339),
		})
	}
}

// castMintRefused answers r, a cast pass's mint, for err: 429 cast_pass_limit
// with Retry-After, 401 account_deleted, else 500.
func castMintRefused(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrCastPassLimit) {
		w.Header().Set("Retry-After", castLimitRetryIn)
		writeJSON(w, http.StatusTooManyRequests, castPassLimit)
		return
	}
	if !accountRefused(w, r, err, "a cast pass") {
		logFailure(r, "the database", "a cast pass", err)
		http.Error(w, errDatabase, http.StatusInternalServerError)
	}
}

// deleteCastSessions -> DELETE /api/v1/me/cast-sessions[?item={id}], with
// the sender's sign-in: the phone stops casting. Every cast session of the
// sender's that has not ended ends, those of the title id alone with
// ?item=, and a pass of the same not traded yet is used up; 204. 401
// account_deleted; 503 cast_unavailable without a database.
func deleteCastSessions(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if st == nil {
			writeJSON(w, http.StatusServiceUnavailable, castUnavailable)
			return
		}
		if _, err := st.EndCastSessions(r.Context(), userID, r.URL.Query().Get("item")); err != nil {
			if !accountRefused(w, r, err, "the end of the cast sessions") {
				logFailure(r, "the database", "the end of the cast sessions", err)
				http.Error(w, errDatabase, http.StatusInternalServerError)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// castGrantOf is what a cast pass for the title it opens: it, its
// segments segs, the episodes of its file files and the sender's rights as
// marks, with the answers the session is served of it.
func castGrantOf(it *katalog.Item, segs []katalog.Segment, files []string, marks string) (store.CastGrant, error) {
	subs, fonts := subtitlesOf(it)
	g := store.CastGrant{ItemID: it.ID, FileIDs: files, Marks: marks}
	for i := range subs {
		g.SubtitleIDs = append(g.SubtitleIDs, subs[i].ID)
		subs[i].URL = castPath(subs[i].URL)
		if subs[i].Styled != nil {
			styled := *subs[i].Styled
			styled.URL = castPath(styled.URL)
			subs[i].Styled = &styled
		}
	}
	for i := range fonts {
		g.FontIDs = append(g.FontIDs, fonts[i].ID)
		fonts[i].URL = castPath(fonts[i].URL)
	}
	// The fonts of the package open with the session where a styled
	// original is drawn with them, as the list offers them.
	subtitles := map[string]any{"subtitles": subs}
	if fonts != nil {
		subtitles["fonts"] = fonts
	}
	detail := *it
	detail.PosterURL = castPath(detail.PosterURL)
	detail.BackdropURL = castPath(detail.BackdropURL)
	// An extra plays under the title's routes the session does not open.
	detail.Extras = nil
	var (
		a   castAnswers
		err error
	)
	if a.Detail, err = json.Marshal(detail); err != nil {
		return g, err
	}
	if a.Subtitles, err = json.Marshal(subtitles); err != nil {
		return g, err
	}
	if a.Segments, err = json.Marshal(segmentsAnswer(it.ID, segs)); err != nil {
		return g, err
	}
	g.Answers, err = json.Marshal(a)
	return g, err
}

// castPassBody is what the TV app brings to POST /api/v1/cast/session.
type castPassBody struct {
	CastPass string `json:"cast_pass"`
}

// postCastSession -> POST /api/v1/cast/session, with no sign-in: the TV app
// brings the cast pass in the body ({"cast_pass": "..."}) and gets the
// session of the sender's for its title, good until DELETE
// /api/v1/cast/session and store.CastSessionTTL at most. The pass is used by
// it: of two that bring one pass, one gets the session. 201 {cast_session,
// item_id, expires_at}; 400 cast_pass_missing; 401 cast_pass_unknown; 409
// cast_pass_used; 410 cast_pass_expired; 403 title_not_allowed where the
// sender's cap does not allow the title (any more); 401 account_deleted; 502
// catalog_unavailable where the catalog can't say. A pass refused for its
// title, or for the catalog, is not used.
func postCastSession(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if st == nil {
			writeJSON(w, http.StatusServiceUnavailable, castUnavailable)
			return
		}
		var body castPassBody
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, castBadPassBody)
			return
		}
		if body.CastPass == "" {
			writeJSON(w, http.StatusBadRequest, castPassMissing)
			return
		}
		pass, err := st.CastPassOf(r.Context(), body.CastPass)
		if castPassRefused(w, r, err) {
			return
		}
		if rights := auth.RightsOfMarks(pass.Marks); rights.MaxRating != nil {
			ok, err := kc.VisibleOne(r.Context(), *rights.MaxRating, pass.ItemID)
			if err != nil {
				logFailure(r, "katalog-api", "what the sender may be served", err)
				writeJSON(w, http.StatusBadGateway, castCatalogGone)
				return
			}
			if !ok {
				writeJSON(w, http.StatusForbidden, castNotAllowed)
				return
			}
		}
		value, sess, err := st.TradeCastPass(r.Context(), pass.UserID, body.CastPass)
		if castPassRefused(w, r, err) {
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"cast_session": value,
			"item_id":      sess.ItemID,
			"expires_at":   sess.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
}

// castPassRefused answers r where err refuses its cast pass, or failed, and
// reports whether it did.
func castPassRefused(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrCastPassUnknown):
		writeJSON(w, http.StatusUnauthorized, castPassUnknown)
	case errors.Is(err, store.ErrCastPassUsed):
		writeJSON(w, http.StatusConflict, castPassUsed)
	case errors.Is(err, store.ErrCastPassExpired):
		writeJSON(w, http.StatusGone, castPassExpired)
	case accountRefused(w, r, err, "a cast session"):
	default:
		logFailure(r, "the database", "a cast session", err)
		http.Error(w, errDatabase, http.StatusInternalServerError)
	}
	return true
}

// castAuth is the middleware of every route of a cast session: the request
// brings a session that has not ended or run out in its Authorization
// header (castScheme), and is served as the sender's, with the sender's
// rights; 401 cast_session_missing or cast_session_invalid otherwise.
func castAuth(st *store.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// An answer to a cast session is the TV's alone: no shared
			// cache keeps it, whatever upstream said (castWriter), and none
			// is read for another type than its own.
			w.Header().Set("Cache-Control", "private")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			h := r.Header.Get("Authorization")
			if !strings.HasPrefix(h, castScheme) {
				writeJSON(w, http.StatusUnauthorized, castNoSession)
				return
			}
			if st == nil {
				writeJSON(w, http.StatusServiceUnavailable, castUnavailable)
				return
			}
			sess, err := st.CastSessionOf(r.Context(), strings.TrimSpace(h[len(castScheme):]))
			if err != nil {
				logFailure(r, "the database", "a cast session", err)
				http.Error(w, errDatabase, http.StatusInternalServerError)
				return
			}
			if sess == nil {
				writeJSON(w, http.StatusUnauthorized, castBadSession)
				return
			}
			ctx := auth.WithCast(r.Context(), sess.UserID, auth.RightsOfMarks(sess.Marks))
			next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, castCtxKey{}, sess)))
		})
	}
}

// castTitle holds a route of one title (its URL parameter id) to the
// session's: 403 cast_other_title for another.
func castTitle(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := castFrom(r.Context()); c == nil || chi.URLParam(r, "id") != c.ItemID {
			writeJSON(w, http.StatusForbidden, castOtherTitle)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// castOwned holds a route of one subtitle or font (its URL parameter id) to
// those of the session's title, as ids names them: 403 cast_other_title for
// another.
func castOwned(ids func(*store.CastSession) []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c := castFrom(r.Context()); c == nil || !slices.Contains(ids(c), chi.URLParam(r, "id")) {
				writeJSON(w, http.StatusForbidden, castOtherTitle)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// getCastSession -> GET /api/v1/cast/session: the session's title and end.
func getCastSession(w http.ResponseWriter, r *http.Request) {
	c := castFrom(r.Context())
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"item_id":    c.ItemID,
		"expires_at": c.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// deleteCastSession -> DELETE /api/v1/cast/session: casting stopped, and the
// session opens nothing after it. 204.
func deleteCastSession(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := st.EndCastSession(r.Context(), castFrom(r.Context()).ID); err != nil {
			logFailure(r, "the database", "the end of a cast session", err)
			http.Error(w, errDatabase, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// castAnswer serves the session's title's answer which pick takes of its
// answers.
func castAnswer(st *store.Store, pick func(castAnswers) json.RawMessage) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := st.CastAnswers(r.Context(), castFrom(r.Context()).ID)
		if errors.Is(err, store.ErrCastSessionGone) {
			// Ended since castAuth found it.
			writeJSON(w, http.StatusUnauthorized, castBadSession)
			return
		}
		var a castAnswers
		if err == nil {
			err = json.Unmarshal(raw, &a)
		}
		if err != nil {
			logFailure(r, "the database", "a cast session's answers", err)
			http.Error(w, errDatabase, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pick(a))
	}
}

// castWindow is the time window an upstream pass of a session is minted for
// (castPassUntil): every request of the session within one window goes
// upstream with one pass, so that chino-stream's caches by pass see one
// session, and a pass is good for castWindow to twice that.
const castWindow = 5 * time.Minute

// castNow is the clock of the upstream passes; a test's to set.
var castNow = time.Now

// castPassUntil is when the upstream pass of a session that ends at end,
// minted at now, runs out: the end of the window after now's, the
// session's end where that is sooner. An ended session gets no pass, so one
// handed out before is good for 2*castWindow at most after it.
func castPassUntil(now, end time.Time) time.Time {
	exp := now.Truncate(castWindow).Add(2 * castWindow)
	if exp.After(end) {
		return end
	}
	return exp
}

// castUpstream is the middleware of a cast session's media routes: the
// request goes upstream with an upstream pass of the session's in its
// ?stream= (castPassUntil), and without anything of the TV's credentials
// (its Authorization, a ?stream= or ?token= it sent); the answer comes back
// cleaned of the pass (castWriter). A route whose answer is text (ranged
// false) asks upstream for all of it: the TV's Range is not passed on, as a
// part of a text can't be cleaned of a pass it holds a part of. If-Range is
// passed on by none.
func castUpstream(signer *auth.Signer, ranged bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := castFrom(r.Context())
			pass, err := signer.MintCast(c.UserID, c.ID, auth.RightsOfMarks(c.Marks), castPassUntil(castNow(), c.ExpiresAt))
			if err != nil {
				logError(r, "the upstream pass of a cast session", err)
				http.Error(w, errPlayback, http.StatusInternalServerError)
				return
			}
			up := r.Clone(r.Context())
			q := up.URL.Query()
			q.Del("token")
			q.Set("stream", pass)
			up.URL.RawQuery = q.Encode()
			up.Header.Del("Authorization")
			up.Header.Del("If-Range")
			if !ranged {
				up.Header.Del("Range")
			}
			cw := &castWriter{w: w, secret: pass}
			defer func() {
				if v := recover(); v != nil {
					if v == http.ErrAbortHandler && cw.held {
						// Nothing of a held answer went out: the TV is told.
						http.Error(w, errPlayback, http.StatusBadGateway)
						return
					}
					panic(v)
				}
			}()
			next.ServeHTTP(cw, up)
			cw.finish()
		})
	}
}

// castPassedOn reports whether an answer of the type contentType goes to
// the TV as it comes: a video's, an audio track's, a picture's or a font's
// bytes, which quote no request. Every other type is held and cleaned
// (castWriter), a playlist under any name (audio/mpegurl too), an SVG and
// an XML or JSON of any family among them, and so is an answer of no type or
// one that does not parse.
func castPassedOn(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	family, sub, _ := strings.Cut(mt, "/")
	if strings.Contains(sub, "mpegurl") || strings.Contains(sub, "svg") ||
		strings.HasSuffix(sub, "+xml") || strings.HasSuffix(sub, "+json") {
		return false
	}
	switch family {
	case "video", "audio", "image", "font":
		return true
	}
	return false
}

// castWriter is the answer to a cast session's media request on its way to
// the TV, Cache-Control private whatever upstream said: an answer that is
// not of a type passed on (castPassedOn) is held, maxHeld bytes at most, and
// goes out with every trace of secret (the upstream pass) taken out of it
// (castClean); any other goes out as it comes. A held answer that is a part
// (206, a Content-Range, multipart/byteranges) or encoded (a
// Content-Encoding but identity) can't be cleaned, and is answered 502.
type castWriter struct {
	w       http.ResponseWriter
	secret  string
	code    int
	held    bool
	body    bytes.Buffer
	over    bool
	refused string
}

// errCastUnclean is a held answer that can't be cleaned, which castWriter
// takes nothing more of.
var errCastUnclean = errors.New("chino-api: a cast session's answer that can't be cleaned")

func (c *castWriter) Header() http.Header { return c.w.Header() }

func (c *castWriter) WriteHeader(code int) {
	if c.code != 0 {
		return
	}
	c.code = code
	h := c.w.Header()
	h.Set("Cache-Control", "private")
	if !bodiedStatus(code) || castPassedOn(h.Get("Content-Type")) {
		c.w.WriteHeader(code)
		return
	}
	c.held = true
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	switch {
	case code == http.StatusPartialContent || h.Get("Content-Range") != "" || strings.HasPrefix(mt, "multipart/"):
		c.refused = "a part of it"
	case slices.ContainsFunc(h.Values("Content-Encoding"), func(v string) bool {
		return v != "" && !strings.EqualFold(strings.TrimSpace(v), "identity")
	}):
		c.refused = "encoded"
	}
}

func (c *castWriter) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.WriteHeader(http.StatusOK)
	}
	if !c.held {
		return c.w.Write(b)
	}
	if c.refused != "" {
		return 0, errCastUnclean
	}
	if c.over || c.body.Len()+len(b) > maxHeld {
		c.over = true
		return 0, errOverHeld
	}
	return c.body.Write(b)
}

// Flush flushes an answer that is not held.
func (c *castWriter) Flush() {
	if f, ok := c.w.(http.Flusher); ok && !c.held && c.code != 0 {
		f.Flush()
	}
}

// finish sends a held answer, cleaned; one longer than maxHeld, or one that
// can't be cleaned, is 502 errPlayback, and logged.
func (c *castWriter) finish() {
	if !c.held {
		return
	}
	if c.over || c.refused != "" {
		why := "longer than what is held of it"
		if c.refused != "" {
			why = c.refused + ", which can't be cleaned"
		}
		slog.Warn("chino-api: a cast session's answer from upstream is " + why + "; answered 502")
		for _, k := range []string{"Content-Length", "Content-Range", "Content-Encoding", "Accept-Ranges", "ETag", "Last-Modified", "Expires", "Vary"} {
			c.w.Header().Del(k)
		}
		http.Error(c.w, errPlayback, http.StatusBadGateway)
		return
	}
	body := castClean(c.body.Bytes(), c.secret)
	c.w.Header().Del("Content-Length")
	c.w.WriteHeader(c.code)
	_, _ = c.w.Write(body)
}

// bodiedStatus reports whether an answer of code has a body.
func bodiedStatus(code int) bool {
	return code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified
}

// castClean is body without secret: the parameter stream=secret taken out of
// every query that holds it, and secret wherever else it is.
func castClean(body []byte, secret string) []byte {
	if secret == "" {
		return body
	}
	p := []byte("stream=" + secret)
	body = bytes.ReplaceAll(body, append([]byte("?"), append(p, '&')...), []byte("?"))
	body = bytes.ReplaceAll(body, append([]byte("&"), p...), nil)
	body = bytes.ReplaceAll(body, append([]byte("?"), p...), nil)
	body = bytes.ReplaceAll(body, p, nil)
	return bytes.ReplaceAll(body, []byte(secret), nil)
}

// castQuality are the shapes of a rung chino-stream serves under
// /api/play/{id}/{quality}/: the transcoded ladder, the stream copy, the
// copied video, a copied audio track and one converted to 5.1.
const castQuality = "(high|medium|low|copy|video|audiocopy[0-9]+|surround[0-9]+)"

// castRoutes registers the routes of a cast session under r (/api/v1): the
// pass's trade, without a sign-in, and the routes the session opens, each
// held to its title.
func castRoutes(r chi.Router, st *store.Store, kc, streamKC *katalog.Client, signer *auth.Signer, g gate) {
	title := g.title("id")
	r.Group(func(r chi.Router) {
		r.Use(middleware.Timeout(2 * time.Minute))
		r.Post("/cast/session", postCastSession(st, kc))
	})
	r.Group(func(r chi.Router) {
		r.Use(middleware.Timeout(2 * time.Minute))
		r.Use(castAuth(st))
		r.Get("/cast/session", getCastSession)
		r.Delete("/cast/session", deleteCastSession(st))
		r.With(castTitle, title).Get("/cast/items/{id}", castAnswer(st, func(a castAnswers) json.RawMessage { return a.Detail }))
		r.With(castTitle, title).Get("/cast/items/{id}/subtitles", castAnswer(st, func(a castAnswers) json.RawMessage { return a.Subtitles }))
		r.With(castTitle, title).Get("/cast/items/{id}/segments", castAnswer(st, func(a castAnswers) json.RawMessage { return a.Segments }))
		r.With(castTitle, title).Get("/cast/items/{id}/progress", getProgress(st))
		r.With(castTitle, title).Post("/cast/items/{id}/progress", postProgress(st, kc))
		r.Post("/cast/play/events", postTelemetry)
	})
	r.Group(func(r chi.Router) {
		r.Use(castAuth(st))
		// textUp: a playlist, /info, a WebVTT, a styled original, which
		// chino-stream may copy the query into, asked for whole; bytesUp: a
		// segment, an init segment, the progressive file, a picture, a font,
		// a range of which goes upstream.
		textUp, bytesUp := castUpstream(signer, false), castUpstream(signer, true)
		item := func(h http.HandlerFunc) http.Handler { return chi.Chain(castTitle, title, textUp).Handler(h) }
		itemBytes := func(h http.HandlerFunc) http.Handler { return chi.Chain(castTitle, title, bytesUp).Handler(h) }
		// The path parameters that go upstream take only the shapes
		// chino-stream serves (castQuality, digits), so that nothing with a
		// dot, a slash or a percent sign goes to it.
		q := "{quality:" + castQuality + "}"
		r.Method(http.MethodGet, "/cast/items/{id}/poster", itemBytes(proxyArtwork(kc, "poster")))
		r.Method(http.MethodGet, "/cast/items/{id}/backdrop", itemBytes(proxyArtwork(kc, "backdrop")))
		r.Method(http.MethodGet, "/cast/items/{id}/play", itemBytes(proxyPlay(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/info", item(proxyPlayInfo(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/master.m3u8", item(proxyHLS(streamKC, "master.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/"+q+"/index.m3u8", item(proxyHLSQ(streamKC, itemUpstream, "index.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/"+q+"/init.mp4", itemBytes(proxyHLSQ(streamKC, itemUpstream, "init.mp4")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/"+q+"/{seg:[0-9]+}.m4s", itemBytes(proxyHLSSegment(streamKC, itemUpstream)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/index.m3u8", item(proxyHLSAudio(streamKC, itemUpstream, "index.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/init.mp4", itemBytes(proxyHLSAudio(streamKC, itemUpstream, "init.mp4")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s", itemBytes(proxyHLSAudioSegment(streamKC, itemUpstream)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:[va][0-9]+}/playlist.m3u8", item(proxyPackagedRendition(streamKC, "playlist.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:[va][0-9]+}/iframes.m3u8", item(proxyPackagedRendition(streamKC, "iframes.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:[va][0-9]+}/init.mp4", itemBytes(proxyPackagedRendition(streamKC, "init.mp4")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s", itemBytes(proxyPackagedSegment(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:s[0-9]+}/playlist.m3u8", item(proxyPackagedRendition(streamKC, "playlist.m3u8")))
		r.Method(http.MethodGet, "/cast/items/{id}/play/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt", item(proxyPackagedSubtitleSegment(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/trickplay/thumbnails.vtt", item(proxyTrickplayVTT(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/trickplay/sprite-{n:[0-9]+}.jpg", itemBytes(proxyTrickplaySprite(streamKC)))
		r.Method(http.MethodGet, "/cast/items/{id}/play/subtitles/{streamIndex:[0-9]+}.vtt", item(proxyEmbeddedSubtitle(streamKC)))
		subtitle := chi.Chain(castOwned(func(c *store.CastSession) []string { return c.SubtitleIDs }), g.subtitle, textUp)
		r.Method(http.MethodGet, "/cast/play/subs/{id}.vtt", subtitle.Handler(proxySidecarSubtitle(streamKC)))
		r.Method(http.MethodGet, "/cast/play/subs/{id}.ass", subtitle.Handler(proxyStyledSubtitle(streamKC)))
		font := chi.Chain(castOwned(func(c *store.CastSession) []string { return c.FontIDs }), g.font, bytesUp)
		for _, ext := range fontExtensions {
			r.Method(http.MethodGet, "/cast/play/fonts/{id}."+ext, font.Handler(proxyFont(streamKC, ext)))
		}
	})
}
