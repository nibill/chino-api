package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/store"
)

// castCatalog is a katalog-api for the cast tests: the films castFilm
// (rated 12), castOther (6) and castAdult (16), and the episodes castE1 and
// castE2 of one file (castE1 holds it, 12), each with a subtitle sub-<id> that has a styled original, a
// bitmap subtitle pgs-<id>, a font font-<id> and an extra; it holds a capped viewer to the cap chino-api
// passes and answers a title's routes only with a bearer, as katalog-api
// does, and counts what it is asked.
type castCatalog struct {
	*httptest.Server
	mu    sync.Mutex
	ages  map[string]int
	asked int
}

const castExtra = "0b6b2d0e-0000-4000-8000-000000000001"

// The titles of the cast tests, by the catalog's ids: lower-case UUIDs.
const (
	castFilm  = "0f000000-0000-4000-8000-000000000001"
	castOther = "0f000000-0000-4000-8000-000000000002"
	castAdult = "0f000000-0000-4000-8000-000000000003"
	castE1    = "0e000000-0000-4000-8000-000000000001"
	castE2    = "0e000000-0000-4000-8000-000000000002"
	castNone  = "0f000000-0000-4000-8000-0000000000ff" // none of the catalog's
)

func newCastCatalog(t *testing.T) *castCatalog {
	t.Helper()
	c := &castCatalog{ages: map[string]int{castFilm: 12, castOther: 6, castAdult: 16, castE1: 12, castE2: 12}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.asked++
		ages := make(map[string]int, len(c.ages))
		for k, v := range c.ages {
			ages[k] = v
		}
		c.mu.Unlock()
		allowed := func(id string) bool {
			age, ok := ages[id]
			if !ok {
				return false
			}
			v, capped := r.URL.Query()["max_rating"]
			if !capped {
				return true
			}
			n, err := strconv.Atoi(v[0])
			return err == nil && age <= n
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/visible":
			out := []string{}
			for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
				if allowed(id) {
					out = append(out, id)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ids": out})
		case len(parts) == 3 && (parts[0] == "subtitles" || parts[0] == "fonts") && parts[2] == "asset":
			item := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(parts[1], "sub-"), "pgs-"), "font-")
			if _, ok := ages[item]; !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"itemId": item, "path": "/x/" + parts[1], "format": "ttf"})
		case parts[0] == "items" && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
			// As katalog-api: a title's routes take a sign-in.
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case len(parts) >= 2 && parts[0] == "items" && !allowed(parts[1]):
			http.NotFound(w, r)
		case len(parts) == 2 && parts[0] == "items":
			id := parts[1]
			item := map[string]any{"id": id, "type": "movie", "title": "Title " + id,
				"subtitles": []any{map[string]any{"id": "sub-" + id, "lang": "en", "format": "srt", "styled_format": "ass"},
					map[string]any{"id": "pgs-" + id, "lang": "de", "format": "pgs"}},
				"fonts":  []any{map[string]any{"id": "font-" + id, "format": "ttf", "names": []string{"Sans"}}},
				"extras": []any{map[string]any{"id": castExtra, "kind": "trailer", "title": "Trailer"}},
			}
			switch id {
			case castE1:
				item["type"], item["covers"], item["episode_number"], item["episodeEnd"], item["parent_id"] = "episode", []string{castE2}, 1, 2, "show"
			case castE2:
				item["type"], item["coveredBy"], item["episode_number"], item["parent_id"] = "episode", castE1, 2, "show"
			}
			_ = json.NewEncoder(w).Encode(item)
		case len(parts) == 3 && parts[0] == "items" && parts[2] == "segments":
			_, _ = io.WriteString(w, `{"items":[{"type":"intro","start_ms":1000,"end_ms":5000}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

// rate rates the title id at age.
func (c *castCatalog) rate(id string, age int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ages[id] = age
}

// questions is how many requests the catalog got so far.
func (c *castCatalog) questions() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked
}

// upstreamReq is a request chino-stream or katalog-manager got: its path,
// its query as it came, the query's stream and token, its Authorization, the
// pass it was let through with (from the header, or from ?stream=) and the
// body it was answered.
type upstreamReq struct {
	path, query, stream, token, authorization, pass, body string
}

// castUpstreamFake is a chino-stream and katalog-manager in one, which
// records what it gets and answers as they do. As chino-stream (since
// e36d558b): a pass in "Authorization: Stream" is the request's credential,
// 401 where it does not verify, and the handlers get the request without it
// and without the query's stream and token (streamWithoutCredentials), so
// that no answer holds it; a pass in ?stream= is taken as before, and copied
// into the answers; a pass's item mark holds it to its title, 403 for any
// other; a bearer is taken. As katalog-manager: a picture is served for a
// pass in ?stream= alone. Its answers: a playlist with the request's query
// copied into each of its addresses, /info and the WebVTT quoting it too,
// segments, pictures and fonts as bytes; a trickplay cue file as a failure
// that quotes the query.
type castUpstreamFake struct {
	*httptest.Server
	mu  sync.Mutex
	got []upstreamReq
}

const castSegment = "\x00\x00\x00\x18ftypiso6 segment bytes"

// teeWriter is an answer and a copy of its body.
type teeWriter struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (t *teeWriter) Write(b []byte) (int, error) {
	t.body.Write(b)
	return t.ResponseWriter.Write(b)
}

func newCastUpstream(t *testing.T) *castUpstreamFake {
	t.Helper()
	u := &castUpstreamFake{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, in *http.Request) {
		got := upstreamReq{path: in.URL.Path, query: in.URL.RawQuery, stream: in.URL.Query().Get("stream"),
			token: in.URL.Query().Get("token"), authorization: in.Header.Get("Authorization")}
		w := &teeWriter{ResponseWriter: rw}
		defer func() {
			got.body = w.body.String()
			u.mu.Lock()
			u.got = append(u.got, got)
			u.mu.Unlock()
		}()
		r, p := in, streamPass{}
		var err error
		switch hp, inHeader := streamHeaderPass(in); {
		case strings.HasPrefix(in.URL.Path, "/api/artwork/"):
			got.pass = got.stream
			_, err = streamVerify(streamKey(), got.stream)
		case inHeader:
			got.pass = hp
			p, err = streamVerifyPass(streamKey(), hp)
			r = streamWithoutCredentials(in)
		case got.stream != "":
			got.pass = got.stream
			p, err = streamVerifyPass(streamKey(), got.stream)
		case !strings.HasPrefix(in.Header.Get("Authorization"), "Bearer "):
			err = errors.New("missing bearer")
		}
		if err != nil {
			http.Error(w, "invalid stream pass", http.StatusUnauthorized)
			return
		}
		if !p.mayServe(streamTitleOf(in.URL.Path)) {
			http.Error(w, "the pass is for another title", http.StatusForbidden)
			return
		}
		q := r.URL.RawQuery
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/trickplay/thumbnails.vtt"):
			http.Error(w, "no cue file for ?"+q, http.StatusInternalServerError)
		case strings.HasSuffix(path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("ETag", `"pl1"`)
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"a0/playlist.m3u8?"+q+"\"\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1\nv0/playlist.m3u8?"+q+"\n")
		case strings.HasSuffix(path, "/info"):
			_ = json.NewEncoder(w).Encode(map[string]any{"durationMs": 0, "master": "master.m3u8?" + q})
		case strings.HasSuffix(path, ".vtt") || strings.HasSuffix(path, ".ass"):
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = io.WriteString(w, "WEBVTT\n\nNOTE asked as ?"+q+"\n")
		case strings.HasPrefix(path, "/api/artwork/"):
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = io.WriteString(w, "jpeg bytes")
		default:
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Cache-Control", "public, max-age=3600, immutable")
			_, _ = io.WriteString(w, castSegment)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

// take is what the upstream got since the last take.
func (u *castUpstreamFake) take() []upstreamReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.got
	u.got = nil
	return out
}

// castWorld is a database, an issuer, the catalog and the upstream the cast
// tests share; router is a chino-api of them, a pod of its own with caches
// of its own each time.
type castWorld struct {
	st  *store.Store
	dsn string
	is  *issuer
	kat *castCatalog
	up  *castUpstreamFake
}

func newCastWorld(t *testing.T) *castWorld {
	t.Helper()
	st, dsn := testStoreAt(t)
	return &castWorld{st: st, dsn: dsn, is: newIssuer(t), kat: newCastCatalog(t), up: newCastUpstream(t)}
}

func (cw *castWorld) router(t *testing.T) http.Handler {
	t.Helper()
	return cw.routerTo(t, cw.up.URL)
}

// routerTo is router with chino-stream at streamURL.
func (cw *castWorld) routerTo(t *testing.T, streamURL string) http.Handler {
	t.Helper()
	return cw.routerOn(t, cw.st, streamURL, cw.up.URL)
}

// routerOn is a chino-api of the store st, with chino-stream at streamURL
// and katalog-manager at artworkURL.
func (cw *castWorld) routerOn(t *testing.T, st *store.Store, streamURL, artworkURL string) http.Handler {
	t.Helper()
	h, err := NewRouter(config.Config{OIDCIssuer: cw.is.URL, OIDCAudience: "chino", OIDCEnabled: true,
		KatalogBaseURL: cw.kat.URL, StreamBaseURL: streamURL, ArtworkBaseURL: artworkURL,
		StreamSigningKey: signingKey}, st, eventsse.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// exec runs sql on the test's schema: a test's way to age what is kept.
func (cw *castWorld) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	c, err := pgx.Connect(context.Background(), cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// count is the one number sql answers on the test's schema.
func (cw *castWorld) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	c, err := pgx.Connect(context.Background(), cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	var n int
	if err := c.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var (
	castPassValue    = regexp.MustCompile(`^cpass_[A-Za-z0-9_-]{43}$`)
	castSessionValue = regexp.MustCompile(`^csess_[A-Za-z0-9_-]{43}$`)
)

// castHeader is the header of a request of the cast session session.
func castHeader(session string) http.Header {
	return http.Header{"Authorization": {"Cast " + session}}
}

// answerOf is w's JSON body.
func answerOf(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %q: %v", w.Code, w.Body, err)
	}
	return body
}

// refusedWith fails t unless w is code with the error errCode.
func refusedWith(t *testing.T, what string, w *httptest.ResponseRecorder, code int, errCode string) {
	t.Helper()
	if w.Code != code {
		t.Errorf("%s: %d %q, want %d %s", what, w.Code, w.Body, code, errCode)
		return
	}
	var body codeAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error != errCode || body.Detail == "" {
		t.Errorf("%s: %q, want the code %s with a detail", what, w.Body, errCode)
	}
}

// mintCastPass is a cast pass of the viewer of header for the title id.
func mintCastPass(t *testing.T, h http.Handler, header http.Header, id string) string {
	t.Helper()
	w := send(h, "POST", "/api/v1/me/items/"+id+"/cast-pass", header, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("a cast pass for %s: %d %q", id, w.Code, w.Body)
	}
	pass, _ := answerOf(t, w)["cast_pass"].(string)
	return pass
}

// tradeCastPass is the TV's trade of pass.
func tradeCastPass(h http.Handler, pass string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(castPassBody{CastPass: pass})
	return send(h, "POST", "/api/v1/cast/session", nil, string(body))
}

// castSessionOf is the session the TV gets for pass.
func castSessionOf(t *testing.T, h http.Handler, pass string) string {
	t.Helper()
	w := tradeCastPass(h, pass)
	if w.Code != http.StatusCreated {
		t.Fatalf("the trade of a cast pass: %d %q", w.Code, w.Body)
	}
	session, _ := answerOf(t, w)["cast_session"].(string)
	return session
}

// castOf is a session of the viewer of header for the title id.
func castOf(t *testing.T, h http.Handler, header http.Header, id string) string {
	t.Helper()
	return castSessionOf(t, h, mintCastPass(t, h, header, id))
}

// castRoutesOfATitle are the routes of a cast session that name a title, a
// subtitle or a font, with their methods.
func castRoutesOfATitle(t *testing.T, h http.Handler) [][2]string {
	t.Helper()
	var out [][2]string
	err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/api/v1/cast/") && strings.Contains(route, "{id}") {
			out = append(out, [2]string{method, route})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// castPathOf is a cast route with title as the title it names (its
// subtitle's, its font's).
func castPathOf(route, title string) string {
	return "/api/v1/cast/" + strings.TrimPrefix(pathOf("/api/v1/"+strings.TrimPrefix(route, "/api/v1/cast/"), title), "/api/v1/")
}

// The phone's pass is good once: the TV that brings it gets a session of the
// sender's for its title, and the pass brought again is refused as used; a
// value of no pass, none and a body of no pass are refused, each with a
// code and a detail the phone can show. The pass itself opens nothing, and
// neither value is kept: the database holds their hashes.
func TestACastPassIsTradedOnce(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)

	w := send(h, "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", sender, "")
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the cast pass: %d %q %q", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	got := answerOf(t, w)
	pass, _ := got["cast_pass"].(string)
	exp, err := time.Parse(time.RFC3339, got["expires_at"].(string))
	if !castPassValue.MatchString(pass) || got["item_id"] != castFilm || err != nil ||
		exp.Before(time.Now().Add(50*time.Second)) || exp.After(time.Now().Add(70*time.Second)) {
		t.Errorf("the cast pass's answer %v", got)
	}
	refusedWith(t, "the pass as a session", do(h, "GET", "/api/v1/cast/session", castHeader(pass)), http.StatusUnauthorized, "cast_session_invalid")

	w = tradeCastPass(h, pass)
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the trade: %d %q", w.Code, w.Body)
	}
	got = answerOf(t, w)
	session, _ := got["cast_session"].(string)
	exp, err = time.Parse(time.RFC3339, got["expires_at"].(string))
	if !castSessionValue.MatchString(session) || got["item_id"] != castFilm || err != nil ||
		exp.Before(time.Now().Add(6*time.Hour-time.Minute)) || exp.After(time.Now().Add(6*time.Hour+time.Minute)) {
		t.Errorf("the trade's answer %v", got)
	}
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusOK || answerOf(t, w)["item_id"] != castFilm {
		t.Errorf("the session: %d %q", w.Code, w.Body)
	}

	refusedWith(t, "the pass brought twice", tradeCastPass(h, pass), http.StatusConflict, "cast_pass_used")
	refusedWith(t, "the pass brought to another pod", tradeCastPass(cw.router(t), pass), http.StatusConflict, "cast_pass_used")
	refusedWith(t, "a value of no pass", tradeCastPass(h, "cpass_"+strings.Repeat("A", 43)), http.StatusUnauthorized, "cast_pass_unknown")
	refusedWith(t, "the session as a pass", tradeCastPass(h, session), http.StatusUnauthorized, "cast_pass_unknown")
	refusedWith(t, "no pass", send(h, "POST", "/api/v1/cast/session", nil, `{}`), http.StatusBadRequest, "cast_pass_missing")
	refusedWith(t, "no JSON", send(h, "POST", "/api/v1/cast/session", nil, `cast_pass=`+pass), http.StatusBadRequest, "cast_pass_missing")
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions`); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}

	for _, table := range []string{"cast_passes", "cast_sessions"} {
		for _, secret := range []string{pass, session, pass[6:], session[6:]} {
			if n := cw.count(t, `SELECT count(*) FROM `+table+` t WHERE strpos(row_to_json(t)::text, $1) > 0`, secret); n != 0 {
				t.Errorf("%s keeps a credential's value", table)
			}
		}
	}
}

// A pass is good for 60 seconds: one brought later is refused as expired,
// one brought just within them is traded.
func TestACastPassIsRefusedAfterAMinute(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)

	late := mintCastPass(t, h, sender, castFilm)
	cw.exec(t, `UPDATE cast_passes SET created_at = created_at - interval '61 seconds'`)
	refusedWith(t, "a pass of 61 seconds", tradeCastPass(h, late), http.StatusGone, "cast_pass_expired")

	inTime := mintCastPass(t, h, sender, castFilm)
	cw.exec(t, `UPDATE cast_passes SET created_at = created_at - interval '55 seconds' WHERE created_at > now() - interval '30 seconds'`)
	if w := tradeCastPass(h, inTime); w.Code != http.StatusCreated {
		t.Errorf("a pass of 55 seconds: %d %q", w.Code, w.Body)
	}
	refusedWith(t, "the late pass still", tradeCastPass(h, late), http.StatusGone, "cast_pass_expired")
}

// A pass is made for a title the sender may play: a title above the
// sender's age-rating cap is 404, as one there is not. A title rated above
// the cap after the pass was made (as another pod of chino-api sees it) is
// refused at the trade, title_not_allowed, and the pass is not used by it.
func TestACastPassAboveTheSendersCapIsRefused(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	capped := bearerWith(t, cw.is, "kid-1", 12)

	for _, id := range []string{castAdult, castNone} {
		if w := send(h, "POST", "/api/v1/me/items/"+id+"/cast-pass", capped, ""); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("a cast pass for %s: %d %q, want 404 not found", id, w.Code, w.Body)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM cast_passes`); n != 0 {
		t.Errorf("%d passes made for titles the sender may not play", n)
	}

	pass := mintCastPass(t, h, capped, castFilm)
	cw.kat.rate(castFilm, 16)
	refusedWith(t, "the trade of a title rated above the cap since", tradeCastPass(cw.router(t), pass), http.StatusForbidden, "title_not_allowed")
	cw.kat.rate(castFilm, 12)
	if w := tradeCastPass(cw.router(t), pass); w.Code != http.StatusCreated {
		t.Errorf("the pass once the title is allowed again: %d %q", w.Code, w.Body)
	}
}

// The sender's cap holds for the session as for the sender: once its title
// is rated above it, every route of the session is 404, as a title there is
// not, and nothing goes upstream.
func TestACastSessionIsHeldToTheSendersCap(t *testing.T) {
	cw := newCastWorld(t)
	session := castOf(t, cw.router(t), bearerWith(t, cw.is, "kid-1", 12), castFilm)
	cw.kat.rate(castFilm, 16)
	h := cw.router(t)
	cw.up.take()
	routes := castRoutesOfATitle(t, h)
	for _, rt := range routes {
		path := castPathOf(rt[1], castFilm)
		if w := do(h, rt[0], path, castHeader(session)); w.Code != http.StatusNotFound || w.Body.String() != "not found\n" {
			t.Errorf("%s %s above the cap: %d %q, want 404 not found", rt[0], path, w.Code, w.Body)
		}
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("went upstream: %v", got)
	}
}

// A session opens its title alone: every route of the session for another
// title, another title's subtitle or font, is refused, cast_other_title,
// before anything goes upstream; its own title's go through.
func TestACastSessionIsForItsTitleAlone(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	routes := castRoutesOfATitle(t, h)
	if len(routes) < 30 {
		t.Fatalf("%d cast routes of a title, want every one of them (30 and more)", len(routes))
	}
	for _, rt := range routes {
		cw.up.take()
		path := castPathOf(rt[1], castOther)
		refusedWith(t, rt[0]+" "+path, do(h, rt[0], path, castHeader(session)), http.StatusForbidden, "cast_other_title")
		if got := cw.up.take(); len(got) != 0 {
			t.Errorf("%s %s: went upstream: %v", rt[0], path, got)
		}
		path = castPathOf(rt[1], castFilm)
		if w := do(h, rt[0], path, castHeader(session)); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized || w.Code == http.StatusNotFound {
			t.Errorf("%s %s: %d %q, want it served", rt[0], path, w.Code, w.Body)
		}
		if w := do(h, rt[0], path, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the session: %d %q, want 401", rt[0], path, w.Code, w.Body)
		}
	}
	// An episode of the title's file is another title: its position is
	// written with the title's, never by itself.
	e1 := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castE1)
	refusedWith(t, "the other episode of the file", send(h, "POST", "/api/v1/cast/items/"+castE2+"/progress", castHeader(e1), `{"position_sec":60}`),
		http.StatusForbidden, "cast_other_title")
}

// A session opens nothing else of the sender's: no route outside /cast takes
// it, as a header, a ?stream= or a ?token=, and none takes the upstream pass
// chino-api hands chino-stream for it, which never reaches the TV.
func TestACastSessionOpensNothingElseOfTheSenders(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	cw.up.take()
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
		t.Fatalf("the master: %d %q", w.Code, w.Body)
	}
	upstream := cw.up.take()[0].pass

	routes := [][2]string{
		{"GET", "/api/v1/me"}, {"GET", "/api/v1/me/continue-watching"}, {"GET", "/api/v1/me/watchlists"},
		{"GET", "/api/v1/me/watched"}, {"GET", "/api/v1/me/settings"}, {"GET", "/api/v1/me/likes"},
		{"GET", "/api/v1/items"}, {"GET", "/api/v1/search?q=a"}, {"GET", "/api/v1/items/" + castFilm},
		{"GET", "/api/v1/items/" + castFilm + "/progress"}, {"POST", "/api/v1/items/" + castFilm + "/progress"},
		{"POST", "/api/v1/me/items/" + castFilm + "/watched"}, {"GET", "/api/v1/items/" + castFilm + "/subtitles"},
		{"GET", "/api/v1/series/show/episodes"}, {"GET", "/api/v1/series/show/next-episode"},
		{"POST", "/api/v1/me/stream-token"}, {"POST", "/api/v1/me/items/" + castFilm + "/cast-pass"},
		{"GET", "/api/v1/items/" + castFilm + "/play/master.m3u8"}, {"GET", "/api/v1/items/" + castFilm + "/poster"},
		{"GET", "/api/v1/items/" + castOther + "/play/master.m3u8"}, {"GET", "/api/v1/play/subs/sub-" + castFilm + ".vtt"},
		{"GET", "/api/v1/items/" + castFilm + "/extras/" + castExtra + "/play/master.m3u8"}, {"GET", "/api/v1/play/zap-feed"},
		{"GET", "/api/v1/play/packaged-ids"}, {"POST", "/api/v1/play/events"}, {"GET", "/api/v1/events"},
		{"GET", "/api/v1/cast/items/" + castFilm + "/extras/" + castExtra + "/play/master.m3u8"},
		{"GET", "/api/v1/cast/series/show/episodes"}, {"GET", "/api/v1/cast/me"},
	}
	for _, rt := range routes {
		sep := "?"
		if strings.Contains(rt[1], "?") {
			sep = "&"
		}
		for name, w := range map[string]*httptest.ResponseRecorder{
			"the session as Cast":           do(h, rt[0], rt[1], castHeader(session)),
			"the session as a bearer":       do(h, rt[0], rt[1], http.Header{"Authorization": {"Bearer " + session}}),
			"the session as ?stream=":       do(h, rt[0], rt[1]+sep+"stream="+session, nil),
			"the session as ?token=":        do(h, rt[0], rt[1]+sep+"token="+session, nil),
			"the upstream pass as ?stream=": do(h, rt[0], rt[1]+sep+"stream="+upstream, nil),
			"the upstream pass as a bearer": do(h, rt[0], rt[1], http.Header{"Authorization": {"Bearer " + upstream}}),
		} {
			if w.Code != http.StatusUnauthorized && w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s, %s: %d %q, want it refused", rt[0], rt[1], name, w.Code, w.Body)
			}
		}
	}
	// The session in the header of another scheme is no session.
	for _, scheme := range []string{"Bearer ", "Basic ", "Xast ", "cast ", ""} {
		refusedWith(t, "the session as "+strconv.Quote(scheme), do(h, "GET", "/api/v1/cast/session",
			http.Header{"Authorization": {scheme + session}}), http.StatusUnauthorized, "cast_session_missing")
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("went upstream: %v", got)
	}
}

// The position the TV writes is the sender's, by the rules of a write of the
// sender's own: for every episode of the title's file, a finished end marks
// them watched; the sender reads it on the phone, the TV reads it back as
// the resume point, and nobody else's rows are touched.
func TestACastSessionWritesTheSendersPosition(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender, other := bearerWith(t, cw.is, "sender-1", nil), bearerWith(t, cw.is, "other-1", nil)
	session := castOf(t, h, sender, castE1)
	// The TV's requests reach another pod of chino-api, which has asked the
	// catalog nothing of the file.
	tv := cw.router(t)

	if w := send(tv, "POST", "/api/v1/cast/items/"+castE1+"/progress", castHeader(session), `{"position_sec":600,"duration_sec":3000}`); w.Code != http.StatusNoContent {
		t.Fatalf("the TV's position: %d %q", w.Code, w.Body)
	}
	if got := positions(t, h, sender, castE1, castE2); got != castE1+"=600 "+castE2+"=600" {
		t.Errorf("the sender's positions %s, want both at 600", got)
	}
	if w := do(tv, "GET", "/api/v1/cast/items/"+castE1+"/progress", castHeader(session)); w.Code != http.StatusOK || answerOf(t, w)["position_sec"] != 600.0 {
		t.Errorf("the TV's resume point: %d %q", w.Code, w.Body)
	}
	if w := send(tv, "POST", "/api/v1/cast/items/"+castE1+"/progress", castHeader(session), `{"position_sec":2950,"duration_sec":3000}`); w.Code != http.StatusNoContent {
		t.Fatalf("the TV's finished position: %d %q", w.Code, w.Body)
	}
	if got := watchedOf(t, cw.st, "sender-1", castE1, castE2); got != castE1+" "+castE2 {
		t.Errorf("watched %q, want both episodes", got)
	}
	if w := do(h, "GET", "/api/v1/items/"+castE2+"/progress", sender); answerOf(t, w)["finished"] != true {
		t.Errorf("the sender's resume point of the finished file: %q", w.Body)
	}
	if got := positions(t, h, other, castE1, castE2); got != castE1+"=0 "+castE2+"=0" {
		t.Errorf("another account's positions %s", got)
	}
	if got := watchedOf(t, cw.st, "other-1", castE1, castE2); got != "" {
		t.Errorf("another account watched %q", got)
	}
}

// What the session is served of its title is what the sender was, its
// addresses those of the session: the detail without its extras, the
// subtitles with their styled originals and the fonts, the segments; the
// catalog is not asked for them again.
func TestACastSessionServesItsTitlesAnswers(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	asked := cw.kat.questions()

	w := do(h, "GET", "/api/v1/cast/items/"+castFilm, castHeader(session))
	detail := answerOf(t, w)
	if w.Code != http.StatusOK || detail["id"] != castFilm || detail["poster_url"] != "/api/v1/cast/items/"+castFilm+"/poster" ||
		detail["backdrop_url"] != "/api/v1/cast/items/"+castFilm+"/backdrop" || detail["extras"] != nil {
		t.Errorf("the detail: %d %q", w.Code, w.Body)
	}
	w = do(h, "GET", "/api/v1/cast/items/"+castFilm+"/subtitles", castHeader(session))
	for _, want := range []string{`"url":"/api/v1/cast/play/subs/sub-` + castFilm + `.vtt"`, `"url":"/api/v1/cast/play/subs/sub-` + castFilm + `.ass"`,
		`"url":"/api/v1/cast/play/fonts/font-` + castFilm + `.ttf"`} {
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("the subtitles lack %s: %d %q", want, w.Code, w.Body)
		}
	}
	w = do(h, "GET", "/api/v1/cast/items/"+castFilm+"/segments", castHeader(session))
	if seg := answerOf(t, w); w.Code != http.StatusOK || seg["item_id"] != castFilm || seg["count"] != 1.0 {
		t.Errorf("the segments: %d %q", w.Code, w.Body)
	}
	for _, body := range []string{do(h, "GET", "/api/v1/cast/items/"+castFilm, castHeader(session)).Body.String(),
		do(h, "GET", "/api/v1/cast/items/"+castFilm+"/subtitles", castHeader(session)).Body.String()} {
		if strings.Contains(body, `"/api/v1/items/`) || strings.Contains(body, `"/api/v1/play/`) {
			t.Errorf("an address outside the session: %s", body)
		}
	}
	if got := cw.kat.questions(); got != asked {
		t.Errorf("the catalog was asked %d times during the session", got-asked)
	}
	for _, path := range []string{"/api/v1/cast/play/subs/sub-" + castFilm + ".vtt", "/api/v1/cast/play/subs/sub-" + castFilm + ".ass", "/api/v1/cast/play/fonts/font-" + castFilm + ".ttf"} {
		if w := do(h, "GET", path, castHeader(session)); w.Code != http.StatusOK {
			t.Errorf("%s: %d %q", path, w.Code, w.Body)
		}
	}
}

// A session's media requests go upstream with an upstream pass of the
// session's, the same on each request of the session within one window and
// another for another session, signed to run out at the end of the next
// window: to chino-stream in "Authorization: Stream <pass>" and nothing in
// the query, to katalog-manager (a picture) in ?stream= alone, and with
// nothing of the TV's: no header, no ?stream= or ?token= of its own, by any
// spelling of their names. What chino-stream answers holds no trace of the
// pass, before any cleaning: the addresses of a playlist keep the rest of
// their query, and the TV gets them as they came; a segment's bytes come
// through as they are.
func TestACastSessionsStreamsCarryNoCredentialOfTheTVs(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	now := pinCastClock(t, time.Now().Truncate(castWindow).Add(time.Minute))
	expires := now.Truncate(castWindow).Add(2 * castWindow)
	cw.up.take()

	w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8?caps=hevc&stream=tv-own&token=tv-own&%73tream=tv-own&%74oken=tv-own", castHeader(session))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "\nv0/playlist.m3u8?caps=hevc\n") || !strings.Contains(body, `URI="a0/playlist.m3u8?caps=hevc"`) ||
		strings.Contains(body, "stream") || strings.Contains(body, "token") || strings.Contains(body, "tv-own") {
		t.Errorf("the master: %d %q", w.Code, body)
	}
	if cl := w.Header().Get("Content-Length"); cl != "" && cl != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length %s for %d bytes", cl, len(body))
	}
	got := cw.up.take()
	if len(got) != 1 || got[0].path != "/api/play/"+castFilm+"/master.m3u8" || got[0].query != "caps=hevc" || got[0].pass == "" ||
		got[0].authorization != "Stream "+got[0].pass || got[0].body != body {
		t.Fatalf("upstream got %+v, want the session's pass in the header alone, and the TV the master as it came", got)
	}
	pass := got[0].pass
	payload, _ := base64.RawURLEncoding.DecodeString(pass[:strings.IndexByte(pass, '.')])
	if !strings.HasPrefix(string(payload), "sender-1;cast=") || !strings.HasSuffix(string(payload), "|"+strconv.FormatInt(expires.Unix(), 10)) {
		t.Errorf("the upstream pass's user part %q, want the sender's, its session's, running out at %d, the end of the next window", payload, expires.Unix())
	}

	for path, picture := range map[string]bool{
		"/api/v1/cast/items/" + castFilm + "/play/v0/playlist.m3u8?caps=hevc&stream=tv-own": false,
		"/api/v1/cast/items/" + castFilm + "/play/info?caps=hevc&token=tv-own":              false,
		"/api/v1/cast/play/subs/sub-" + castFilm + ".vtt?stream=tv-own":                     false,
		"/api/v1/cast/items/" + castFilm + "/play/subtitles/2.vtt":                          false,
		"/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s?stream=tv-own":           false,
		"/api/v1/cast/items/" + castFilm + "/play/high/3.m4s?%73tream=tv-own":               false,
		"/api/v1/cast/items/" + castFilm + "/poster?stream=tv-own&token=tv-own":             true,
	} {
		header := castHeader(session)
		w := do(h, "GET", path, header)
		if w.Code != http.StatusOK || holdsPass(w.Body.String(), pass) || strings.Contains(w.Body.String(), "tv-own") {
			t.Errorf("%s: %d %q", path, w.Code, w.Body)
		}
		if strings.HasSuffix(path, ".m4s") && w.Body.String() != castSegment {
			t.Errorf("%s: the segment's bytes changed: %q", path, w.Body)
		}
		for _, g := range cw.up.take() {
			q, _ := url.ParseQuery(g.query)
			switch {
			case q.Has("token") || strings.Contains(g.query, "tv-own"):
				t.Errorf("%s: upstream got the TV's query %q", path, g.query)
			case picture && (g.stream != pass || g.authorization != "" || len(q["stream"]) != 1):
				t.Errorf("%s: katalog-manager got %+v, want the session's pass in ?stream= alone", path, g)
			case !picture && (g.authorization != "Stream "+pass || q.Has("stream")):
				t.Errorf("%s: chino-stream got %+v, want the session's pass in the header alone", path, g)
			case !picture && holdsPass(g.body, pass):
				t.Errorf("%s: chino-stream answered the pass: %q", path, g.body)
			}
		}
	}

	if other := cw.up.take(); len(other) != 0 {
		t.Fatalf("left over: %v", other)
	}
	second := castOf(t, h, sender, castFilm)
	cw.up.take()
	do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(second))
	if got := cw.up.take(); len(got) != 1 || got[0].pass == pass || got[0].pass == "" {
		t.Errorf("another session's upstream pass: %+v", got)
	}
}

// Casting stopped (DELETE /cast/session) ends the session: it opens nothing
// after it, and is not ended twice.
func TestStoppingACastEndsItsSession(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	still := castOf(t, h, sender, castFilm)
	if w := do(h, "DELETE", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %q", w.Code, w.Body)
	}
	for _, rt := range [][2]string{{"GET", "/api/v1/cast/session"}, {"DELETE", "/api/v1/cast/session"}, {"GET", "/api/v1/cast/items/" + castFilm},
		{"GET", "/api/v1/cast/items/" + castFilm + "/progress"}, {"GET", "/api/v1/cast/items/" + castFilm + "/play/master.m3u8"}, {"POST", "/api/v1/cast/play/events"}} {
		refusedWith(t, rt[0]+" "+rt[1]+" after the stop", do(h, rt[0], rt[1], castHeader(session)), http.StatusUnauthorized, "cast_session_invalid")
	}
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(still)); w.Code != http.StatusOK {
		t.Errorf("another session of the sender's: %d %q", w.Code, w.Body)
	}
}

// A session lasts 6 hours at most: past them it opens nothing, and its
// upstream pass, signed to run out with it, is refused by chino-stream too.
func TestACastSessionEndsAfterSixHours(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
		t.Fatalf("within the 6 hours: %d %q", w.Code, w.Body)
	}
	cw.exec(t, `UPDATE cast_sessions SET created_at = created_at - interval '5 hours 59 minutes', expires_at = expires_at - interval '5 hours 59 minutes'`)
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusOK {
		t.Errorf("after 5 hours 59 minutes: %d %q", w.Code, w.Body)
	}
	cw.exec(t, `UPDATE cast_sessions SET created_at = created_at - interval '61 seconds', expires_at = expires_at - interval '61 seconds'`)
	cw.up.take()
	for _, rt := range [][2]string{{"GET", "/api/v1/cast/session"}, {"GET", "/api/v1/cast/items/" + castFilm}, {"POST", "/api/v1/cast/items/" + castFilm + "/progress"},
		{"GET", "/api/v1/cast/items/" + castFilm + "/play/master.m3u8"}, {"GET", "/api/v1/cast/items/" + castFilm + "/poster"}} {
		refusedWith(t, rt[0]+" "+rt[1]+" after 6 hours", do(h, rt[0], rt[1], castHeader(session)), http.StatusUnauthorized, "cast_session_invalid")
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("went upstream: %v", got)
	}
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions WHERE expires_at - created_at = interval '6 hours'`); n != 1 {
		t.Errorf("%d sessions of 6 hours", n)
	}
}

// Two TVs racing with one pass, on two pods of chino-api: one gets the
// session, every other is told the pass was used.
func TestTwoTVsWithOnePassOneWins(t *testing.T) {
	cw := newCastWorld(t)
	pods := []http.Handler{cw.router(t), cw.router(t)}
	for round := 0; round < 5; round++ {
		pass := mintCastPass(t, pods[0], bearerWith(t, cw.is, "sender-"+strconv.Itoa(round), nil), castFilm)
		const tvs = 12
		codes := make([]int, tvs)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range tvs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = tradeCastPass(pods[i%2], pass).Code
			}()
		}
		close(start)
		wg.Wait()
		won, used := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				won++
			case http.StatusConflict:
				used++
			}
		}
		if won != 1 || used != tvs-1 {
			t.Errorf("round %d: %d won and %d were told used, want 1 and %d: %v", round, won, used, tvs-1, codes)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions`); n != 5 {
		t.Errorf("%d sessions of 5 passes", n)
	}
}

// An account gets 10 cast passes a minute: the 11th is refused with a code
// and Retry-After, another account's are not, and a minute later there are
// 10 more.
func TestCastPassesAreLimitedPerAccount(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	for range store.CastPassesPerMinute {
		mintCastPass(t, h, sender, castFilm)
	}
	w := send(h, "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", sender, "")
	refusedWith(t, "the 11th pass", w, http.StatusTooManyRequests, "cast_pass_limit")
	if w.Header().Get("Retry-After") != "60" {
		t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	mintCastPass(t, h, bearerWith(t, cw.is, "other-1", nil), castFilm)
	cw.exec(t, `UPDATE cast_passes SET created_at = created_at - interval '61 seconds' WHERE user_id = 'sender-1'`)
	mintCastPass(t, h, sender, castFilm)
}

// An account whose deletion has begun casts nothing: its sessions and passes
// are deleted with it, and it gets no new pass.
func TestADeletedAccountsCastsEnd(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	pass := mintCastPass(t, h, sender, castFilm)
	d, err := cw.st.DeleteUserData(context.Background(), "sender-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, "the session after the deletion", do(h, "GET", "/api/v1/cast/session", castHeader(session)), http.StatusUnauthorized, "cast_session_invalid")
	refusedWith(t, "the pass after the deletion", tradeCastPass(h, pass), http.StatusUnauthorized, "cast_pass_unknown")
	refusedWith(t, "a new pass", send(h, "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", sender, ""), http.StatusUnauthorized, "account_deleted")
	if n := cw.count(t, `SELECT (SELECT count(*) FROM cast_passes) + (SELECT count(*) FROM cast_sessions)`); n != 0 {
		t.Errorf("%d cast rows left of the deleted account", n)
	}
}

// Nothing of a pass, a session or the upstream pass reaches what chino-api
// writes: the request log, its log lines (an upstream that failed quoting
// the query, one that could not be reached, the playback events the TV
// sends with them in) and slog.
func TestNothingOfACastIsLogged(t *testing.T) {
	cw := newCastWorld(t)
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = wr // NewRouter hands its request logger os.Stdout
	h := cw.router(t)
	gone := cw.routerTo(t, "http://127.0.0.1:1")
	os.Stdout = stdout
	var appLog, slogged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogged, nil)))
	log.SetOutput(&appLog) // after slog's, which takes the log package's output
	t.Cleanup(func() { slog.SetDefault(prev); log.SetOutput(os.Stderr) })

	sender := bearerWith(t, cw.is, "sender-1", nil)
	pass := mintCastPass(t, h, sender, castFilm)
	session := castSessionOf(t, h, pass)
	tradeCastPass(h, pass)
	cw.up.take()
	do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8?caps=hevc", castHeader(session))
	upstream := cw.up.take()[0].pass
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/trickplay/thumbnails.vtt", castHeader(session)); w.Code != http.StatusInternalServerError {
		t.Errorf("the failing upstream: %d %q", w.Code, w.Body)
	}
	if w := do(gone, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8?caps=hevc", castHeader(session)); w.Code != http.StatusBadGateway {
		t.Errorf("the upstream not reached: %d %q", w.Code, w.Body)
	}
	events := `{"sessionId":"s1","events":[{"ts":1,"kind":"hls_fatal","itemId":"` + castFilm + `","payload":{` +
		`"reason":"401 for Authorization: Cast ` + session + `","pass":"` + pass + `",` +
		`"url":"http://x/api/play/` + castFilm + `/v0/playlist.m3u8?stream=` + upstream + `"}}]}`
	if w := send(h, "POST", "/api/v1/cast/play/events", castHeader(session), events); w.Code != http.StatusNoContent {
		t.Errorf("the playback events: %d %q", w.Code, w.Body)
	}
	do(h, "GET", "/api/v1/cast/items/"+castOther, castHeader(session))
	do(h, "DELETE", "/api/v1/cast/session", castHeader(session))
	do(h, "GET", "/api/v1/cast/session", castHeader(session))
	tradeCastPass(h, "cpass_"+strings.Repeat("B", 43))

	_ = wr.Close()
	requestLog, _ := io.ReadAll(rd)
	if !strings.Contains(appLog.String(), "chino-stream did not answer") || !strings.Contains(appLog.String(), "chino-stream answered 500") ||
		!strings.Contains(appLog.String(), `"kind":"hls_fatal"`) || !strings.Contains(string(requestLog), "/api/v1/cast/session") {
		t.Fatalf("the logs lack what they should hold:\n%s\n%s", appLog.String(), requestLog)
	}
	sig := upstream[strings.IndexByte(upstream, '.')+1:]
	for what, text := range map[string]string{"the request log": string(requestLog), "the log": appLog.String(), "slog": slogged.String()} {
		for name, secret := range map[string]string{"the pass": pass[6:], "the session": session[6:], "the upstream pass": sig,
			"the upstream pass's user part": upstream[:strings.IndexByte(upstream, '.')]} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds %s:\n%s", what, name, text)
			}
		}
	}
}
