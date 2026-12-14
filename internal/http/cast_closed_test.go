package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/store"
)

// The cast routes fail closed: an answer chino-api can't clean whole does not
// reach the TV, a path parameter that is not of a shape chino-stream serves
// goes nowhere, and what a session holds ends when the sender says so, or
// soon after on its own.

// pinCastClock sets the clock of the upstream passes to at until the test
// ends, and answers at.
func pinCastClock(t *testing.T, at time.Time) time.Time {
	t.Helper()
	castNow = func() time.Time { return at }
	t.Cleanup(func() { castNow = time.Now })
	return at
}

// castOrigin is a chino-stream of a test's: answer serves every request,
// and each request it got is kept.
type castOrigin struct {
	*httptest.Server
	mu  sync.Mutex
	got []*http.Request
}

func newCastOrigin(t *testing.T, answer http.HandlerFunc) *castOrigin {
	t.Helper()
	o := &castOrigin{}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.got = append(o.got, r.Clone(context.Background()))
		o.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(o.Close)
	return o
}

// take is what the origin got since the last take.
func (o *castOrigin) take() []*http.Request {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := o.got
	o.got = nil
	return out
}

// passOf is the upstream pass of the one request got holds: chino-stream's
// in its "Authorization: Stream" header and in no query, katalog-manager's
// (a picture's) in its ?stream= and no header. It fails t for none, a pass
// in the other place, or more requests.
func passOf(t *testing.T, what string, got []*http.Request) string {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("%s: upstream got %d requests, want one", what, len(got))
	}
	r := got[0]
	if strings.HasPrefix(r.URL.Path, "/api/artwork/") {
		if r.URL.Query().Get("stream") == "" || r.Header.Get("Authorization") != "" {
			t.Fatalf("%s: katalog-manager got no pass in ?stream= alone", what)
		}
		return r.URL.Query().Get("stream")
	}
	if streamPassOf(r) == "" || r.URL.Query().Has("stream") {
		t.Fatalf("%s: chino-stream got no pass in its header alone", what)
	}
	return streamPassOf(r)
}

// streamPassOf is the pass of r's "Authorization: Stream" header; "" for
// none.
func streamPassOf(r *http.Request) string {
	p, _ := streamHeaderPass(r)
	return p
}

// upstreamPassOf is the pass r came upstream with: in its header, or a
// picture's in ?stream=.
func upstreamPassOf(r *http.Request) string {
	if p := streamPassOf(r); p != "" {
		return p
	}
	return r.URL.Query().Get("stream")
}

// castPlaylistOf is a master playlist as a chino-stream that wrote its pass
// into its answers would write one for r, as one before e36d558b did for a
// pass in ?stream=: the pass and the request's query copied into each of its
// addresses. The cleaning of a text answer is tested with it.
func castPlaylistOf(r *http.Request) string {
	q := r.URL.RawQuery
	if p := streamPassOf(r); p != "" {
		q = strings.TrimSuffix("stream="+p+"&"+q, "&")
	}
	return "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv0/playlist.m3u8?" + q + "\n#EXT-X-STREAM-INF:BANDWIDTH=2\nv1/playlist.m3u8?" + q + "\n"
}

// castCleanPlaylist is castPlaylistOf for a request whose query held the
// pass alone, cleaned.
const castCleanPlaylist = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv0/playlist.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nv1/playlist.m3u8\n"

// holdsPass reports whether body holds anything of the upstream pass pass:
// its user part or its signature.
func holdsPass(body, pass string) bool {
	dot := strings.IndexByte(pass, '.')
	return strings.Contains(body, pass[:dot]) || strings.Contains(body, pass[dot+1:])
}

// passEnd is when the upstream pass pass runs out, as its user part says.
func passEnd(t *testing.T, pass string) time.Time {
	t.Helper()
	payload, err := base64.RawURLEncoding.DecodeString(pass[:strings.IndexByte(pass, '.')])
	if err != nil {
		t.Fatal(err)
	}
	s := string(payload)
	n, err := strconv.ParseInt(s[strings.LastIndexByte(s, '|')+1:], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(n, 0)
}

// hashOf is the hash a pass or a session is kept by.
func hashOf(v string) []byte {
	h := sha256.Sum256([]byte(v))
	return h[:]
}

// A TV's Range on a route whose answer is text does not go upstream (nor an
// If-Range on any route): the TV gets the whole answer, cleaned, whatever
// ranges it asked, so that no two answers hold the two halves of a pass.
// Where a range does go upstream, on a route of bytes, and the answer is a
// part of a text (206, a Content-Range, several ranges in
// multipart/byteranges), it is 502; a part of a segment goes through.
func TestARangeOfACastSessionsTextGetsNoPartOfItsPass(t *testing.T) {
	cw := newCastWorld(t)
	origin := newCastOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m4s") {
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(castSegment))
			return
		}
		// Every other answer as a playlist that honours ranges, the init
		// segment's route too.
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), strings.NewReader(castPlaylistOf(r)))
	})
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	origin.take()

	ranges := []string{"bytes=0-3,10-400", "bytes=0-70", "bytes=71-"}
	for _, path := range []string{"/api/v1/cast/items/" + castFilm + "/play/master.m3u8", "/api/v1/cast/items/" + castFilm + "/play/high/index.m3u8",
		"/api/v1/cast/items/" + castFilm + "/play/v0/playlist.m3u8", "/api/v1/cast/items/" + castFilm + "/play/info", "/api/v1/cast/play/subs/sub-" + castFilm + ".vtt"} {
		for _, rng := range ranges {
			header := castHeader(session)
			header.Set("Range", rng)
			header.Set("If-Range", `"x"`)
			w := do(h, "GET", path, header)
			got := origin.take()
			pass := passOf(t, path, got)
			if got[0].Header.Get("Range") != "" || got[0].Header.Get("If-Range") != "" {
				t.Errorf("%s, %s: the range went upstream: %q %q", path, rng, got[0].Header.Get("Range"), got[0].Header.Get("If-Range"))
			}
			if w.Code != http.StatusOK || w.Header().Get("Content-Range") != "" || w.Body.String() != castCleanPlaylist || holdsPass(w.Body.String(), pass) {
				t.Errorf("%s, %s: %d %q %q, want the whole answer, cleaned", path, rng, w.Code, w.Header().Get("Content-Range"), w.Body)
			}
		}
	}

	// The two halves of a pass, one range each, and several ranges at once,
	// on a route whose ranges go upstream.
	for _, rng := range ranges {
		header := castHeader(session)
		header.Set("Range", rng)
		w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/high/init.mp4", header)
		got := origin.take()
		pass := passOf(t, rng, got)
		if got[0].Header.Get("Range") != rng {
			t.Errorf("%s: upstream got the range %q, want the TV's", rng, got[0].Header.Get("Range"))
		}
		if w.Code != http.StatusBadGateway || holdsPass(w.Body.String(), pass) || w.Header().Get("Content-Range") != "" ||
			strings.Contains(w.Header().Get("Content-Type"), "multipart") {
			t.Errorf("a part of a text, %s: %d %q %q, want 502", rng, w.Code, w.Header(), w.Body)
		}
	}

	// A part of a segment is a part of bytes, and goes through; several
	// parts of one come as multipart/byteranges, which is not passed on.
	header := castHeader(session)
	header.Set("Range", "bytes=0-3")
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/v0/seg-00001.m4s", header); w.Code != http.StatusPartialContent ||
		w.Body.String() != castSegment[:4] || w.Header().Get("Content-Range") != "bytes 0-3/"+strconv.Itoa(len(castSegment)) {
		t.Errorf("a range of a segment: %d %q %q", w.Code, w.Header().Get("Content-Range"), w.Body)
	}
	header.Set("Range", "bytes=0-3,8-12")
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/v0/seg-00001.m4s", header); w.Code != http.StatusBadGateway {
		t.Errorf("several ranges of a segment: %d %q, want 502", w.Code, w.Body)
	}
	origin.take()
}

// What chino-api passes to the TV as it comes is a video's, an audio
// track's, a picture's or a font's bytes alone: a playlist under any other
// name, an answer of no type, of a type ProxyStream turns into
// application/octet-stream (but on a font's route) or of any other is
// cleaned, on every route. A
// body that has to be cleaned and comes compressed is cleaned where Go's
// transport asked for the compression and undid it, and 502 where it did not
// (an encoding it did not ask for, a gzip it did not ask for because a range
// went upstream).
func TestACastAnswerOfAnyTypeButMediaIsCleaned(t *testing.T) {
	cw := newCastWorld(t)
	var (
		mu       sync.Mutex
		typ, enc string
	)
	origin := newCastOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ty, en := typ, enc
		mu.Unlock()
		body := []byte(castPlaylistOf(r))
		if en == "gzip" || en == "gzip if asked" && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			var b bytes.Buffer
			z := gzip.NewWriter(&b)
			_, _ = z.Write(body)
			_ = z.Close()
			body = b.Bytes()
			w.Header().Set("Content-Encoding", "gzip")
		} else if en != "" && en != "gzip if asked" {
			w.Header().Set("Content-Encoding", en)
		}
		if ty == "" {
			w.Header()["Content-Type"] = nil // no type, and none sniffed
		} else {
			w.Header().Set("Content-Type", ty)
		}
		_, _ = w.Write(body)
	})
	answer := func(ty, en string) {
		mu.Lock()
		typ, enc = ty, en
		mu.Unlock()
	}
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	origin.take()

	for _, ty := range []string{"application/vnd.apple.mpegurl", "application/mpegurl", "application/x-mpegURL", "audio/mpegurl",
		"audio/x-mpegurl", "application/octet-stream", "", "text/html", "text/plain", "image/svg+xml", "application/dash+xml",
		"application/json", "application/x-unknown", "video/x-thing+xml", "not a type;;"} {
		answer(ty, "")
		for _, path := range []string{"/api/v1/cast/items/" + castFilm + "/play/master.m3u8", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s",
			"/api/v1/cast/items/" + castFilm + "/poster", "/api/v1/cast/play/fonts/font-" + castFilm + ".woff2"} {
			w := do(h, "GET", path, castHeader(session))
			got := origin.take()
			pass := passOf(t, path, got)
			// A font's route passes application/octet-stream, which
			// ProxyStream makes of every type it does not serve, as a
			// font's file: unread, as it came.
			if strings.HasPrefix(path, "/api/v1/cast/play/fonts/") && w.Code == http.StatusOK && w.Body.String() == castPlaylistOf(got[0]) &&
				w.Header().Get("Content-Type") == "application/octet-stream" {
				continue
			}
			if w.Code != http.StatusOK || w.Body.String() != castCleanPlaylist || holdsPass(w.Body.String(), pass) {
				t.Errorf("%s answered as %q: %d %q, want it cleaned", path, ty, w.Code, w.Body)
			}
		}
	}

	// gzip that the transport asked for and undid: cleaned.
	answer("application/vnd.apple.mpegurl", "gzip if asked")
	w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session))
	got := origin.take()
	pass := passOf(t, "gzip", got)
	if !strings.Contains(got[0].Header.Get("Accept-Encoding"), "gzip") {
		t.Errorf("the transport asked for no gzip: %q", got[0].Header.Get("Accept-Encoding"))
	}
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "" || w.Body.String() != castCleanPlaylist || holdsPass(w.Body.String(), pass) {
		t.Errorf("a gzip-encoded playlist: %d %q %q, want it undone and cleaned", w.Code, w.Header().Get("Content-Encoding"), w.Body)
	}
	// Compressed as nobody asked: 502, nothing of it out.
	for _, c := range []struct{ enc, path, rng string }{
		{"br", "/api/v1/cast/items/" + castFilm + "/play/master.m3u8", ""},
		{"deflate", "/api/v1/cast/items/" + castFilm + "/play/info", ""},
		{"gzip, br", "/api/v1/cast/items/" + castFilm + "/play/high/index.m3u8", ""},
		{"gzip", "/api/v1/cast/items/" + castFilm + "/play/high/init.mp4", "bytes=0-"},
	} {
		answer("application/vnd.apple.mpegurl", c.enc)
		header := castHeader(session)
		if c.rng != "" {
			header.Set("Range", c.rng)
		}
		w := do(h, "GET", c.path, header)
		pass := passOf(t, c.enc, origin.take())
		if w.Code != http.StatusBadGateway || w.Header().Get("Content-Encoding") != "" || holdsPass(w.Body.String(), pass) {
			t.Errorf("%s encoded %q: %d %q %q, want 502", c.path, c.enc, w.Code, w.Header().Get("Content-Encoding"), w.Body)
		}
	}
	// A playlist that holds the pass, under a media type on a route of
	// bytes, goes out as bytes: chino-stream's unread, as it came; a
	// picture's, watched, refused.
	answer("video/mp4", "")
	w = do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/v0/seg-00001.m4s", castHeader(session))
	if got := origin.take(); len(got) != 1 || w.Code != http.StatusOK || w.Body.String() != castPlaylistOf(got[0]) {
		t.Errorf("a segment: %d %q, want it as it came", w.Code, w.Body)
	}
	answer("image/jpeg", "")
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/poster", castHeader(session)); w.Code != http.StatusBadGateway ||
		holdsPass(w.Body.String(), passOf(t, "a picture", origin.take())) {
		t.Errorf("a picture that holds the pass: %d %q, want 502", w.Code, w.Body)
	}
}

// Wherever an answer quotes the pass, it is taken out: as stream=, bare, and
// percent-encoded inside another parameter's value.
func TestACastAnswerQuotingThePassAnyHowIsCleaned(t *testing.T) {
	cw := newCastWorld(t)
	origin := newCastOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		p := upstreamPassOf(r)
		if strings.HasSuffix(r.URL.Path, "/info") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"bare":"` + p + `","next":"/x?next=%2Fplay%3Fstream%3D` + p + `&a=1","said":"pass ` + p + ` given"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-SESSION-DATA:DATA-ID=\"k\",VALUE=\"" + p + "\"\nv0/playlist.m3u8?next=%2Fplay%3Fstream%3D" + p + "\n"))
	})
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	origin.take()
	for path, want := range map[string]string{
		"/api/v1/cast/items/" + castFilm + "/play/info":        `{"bare":"","next":"/x?next=%2Fplay%3Fstream%3D&a=1","said":"pass  given"}`,
		"/api/v1/cast/items/" + castFilm + "/play/master.m3u8": "#EXTM3U\n#EXT-X-SESSION-DATA:DATA-ID=\"k\",VALUE=\"\"\nv0/playlist.m3u8?next=%2Fplay%3Fstream%3D\n",
	} {
		w := do(h, "GET", path, castHeader(session))
		pass := passOf(t, path, origin.take())
		if w.Code != http.StatusOK || holdsPass(w.Body.String(), pass) || w.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", path, w.Code, w.Body, want)
		}
	}
}

// The path parameters a cast route sends upstream take only the shapes
// chino-stream serves: a rung by its words and patterns, a stream index by
// its digits. Nothing with a dot, a slash or a percent sign, encoded once or
// twice, goes upstream; the shapes it serves do.
func TestACastSessionsPathsTakeOnlyTheShapesUpstreamServes(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	cw.up.take()
	for _, path := range []string{
		"/api/v1/cast/items/" + castFilm + "/play/%2E%2E%2Fother%2Fv0/index.m3u8",
		"/api/v1/cast/items/" + castFilm + "/play/%252E%252E%252Fother/index.m3u8",
		"/api/v1/cast/items/" + castFilm + "/play/../index.m3u8",
		"/api/v1/cast/items/" + castFilm + "/play/subtitles/%2E%2E%2F%2E%2E%2Fsubs%2Fsub-" + castOther + ".vtt",
		"/api/v1/cast/items/" + castFilm + "/play/%2E%2E/init.mp4",
		"/api/v1/cast/items/" + castFilm + "/play/high%2F..%2F..%2Fother%2Fhigh/1.m4s",
		"/api/v1/cast/items/" + castFilm + "/play/high./index.m3u8",
		"/api/v1/cast/items/" + castFilm + "/play/subtitles/-1.vtt",
		"/api/v1/cast/items/" + castFilm + "/play/subtitles/1%2E.vtt",
	} {
		if w := do(h, "GET", path, castHeader(session)); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d %q, want no route", path, w.Code, w.Body)
		}
		if got := cw.up.take(); len(got) != 0 {
			t.Errorf("%s went upstream as %+v", path, got)
		}
	}
	// The sender's own route of a stream index is held to digits too.
	if w := do(h, "GET", "/api/v1/items/"+castFilm+"/play/subtitles/%2E%2E%2F%2E%2E%2Fsubs%2Fsub-"+castOther+".vtt", sender); w.Code != http.StatusNotFound {
		t.Errorf("the sender's route of a stream index: %d %q", w.Code, w.Body)
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("the sender's route of a stream index went upstream as %+v", got)
	}
	for path, upstream := range map[string]string{
		"high/index.m3u8":        "/api/play/" + castFilm + "/high/index.m3u8",
		"low/7.m4s":              "/api/play/" + castFilm + "/low/7.m4s",
		"copy/init.mp4":          "/api/play/" + castFilm + "/copy/init.mp4",
		"video/index.m3u8":       "/api/play/" + castFilm + "/video/index.m3u8",
		"audiocopy1/3.m4s":       "/api/play/" + castFilm + "/audiocopy1/3.m4s",
		"surround12/init.mp4":    "/api/play/" + castFilm + "/surround12/init.mp4",
		"subtitles/12.vtt":       "/api/play/" + castFilm + "/subtitles/12.vtt",
		"audio/2/index.m3u8":     "/api/play/" + castFilm + "/audio/2/index.m3u8",
		"a1/seg-00002.m4s":       "/api/play/" + castFilm + "/a1/seg-00002.m4s",
		"s3/seg-00004.vtt":       "/api/play/" + castFilm + "/s3/seg-00004.vtt",
		"trickplay/sprite-2.jpg": "/api/play/" + castFilm + "/trickplay/sprite-2.jpg",
	} {
		w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/"+path, castHeader(session))
		got := cw.up.take()
		if w.Code != http.StatusOK || len(got) != 1 || got[0].path != upstream {
			t.Errorf("%s: %d, upstream got %+v, want %s", path, w.Code, got, upstream)
		}
	}
}

// Every answer under /api/v1/cast is the TV's alone: Cache-Control private
// (no-store where it carries a credential), the upstream's public replaced,
// on the segments and pictures too, and nosniff, on the stored JSON answers
// as on the proxied ones. None of them, whatever its type, holds anything of
// the upstream pass.
func TestACastSessionsAnswersAreKeptByNoSharedCache(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	cw.up.take()
	only := func(what string, w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if cc := w.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != want {
			t.Errorf("%s: Cache-Control %q, want %s alone", what, cc, want)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", what)
		}
	}
	routes := castRoutesOfATitle(t, h)
	for _, rt := range routes {
		path := castPathOf(rt[1], castFilm)
		w := do(h, rt[0], path, castHeader(session))
		only(rt[0]+" "+path, w, "private")
		for _, g := range cw.up.take() {
			if holdsPass(w.Body.String(), g.pass) {
				t.Errorf("%s %s holds the upstream pass: %q", rt[0], path, w.Body)
			}
		}
	}
	for _, path := range []string{"/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s", "/api/v1/cast/items/" + castFilm + "/poster"} {
		w := do(h, "GET", path, castHeader(session))
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d", path, w.Code)
		}
		only(path+", public upstream", w, "private")
	}
	only("a request of no session", do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", nil), "private")
	only("a request of an ended session", do(h, "GET", "/api/v1/cast/items/"+castFilm, castHeader("csess_"+strings.Repeat("A", 43))), "private")
	only("the playback events", send(h, "POST", "/api/v1/cast/play/events", castHeader(session), `{"sessionId":"s","events":[]}`), "private")
	only("the session", do(h, "GET", "/api/v1/cast/session", castHeader(session)), "no-store")
	cw.up.take()
}

// The sender ends the cast from the phone: DELETE /api/v1/me/cast-sessions
// ends every session of the sender's, and ?item= those of one title alone; a
// pass not traded yet is used up with them. The TV's session is then 401
// cast_session_invalid; another account's sessions go on.
func TestTheSenderEndsTheCast(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender, other := bearerWith(t, cw.is, "sender-1", nil), bearerWith(t, cw.is, "other-1", nil)
	film, episode := castOf(t, h, sender, castFilm), castOf(t, h, sender, castE1)
	pending := mintCastPass(t, h, sender, castFilm)
	theirs := castOf(t, h, other, castFilm)
	live := func(what, session string, want bool) {
		t.Helper()
		w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session))
		if want && w.Code != http.StatusOK {
			t.Errorf("%s: %d %q, want it going on", what, w.Code, w.Body)
		}
		if !want {
			refusedWith(t, what, w, http.StatusUnauthorized, "cast_session_invalid")
		}
	}

	for name, header := range map[string]http.Header{"no sign-in": nil, "the session as a bearer": {"Authorization": {"Bearer " + film}},
		"the session": castHeader(film)} {
		if w := do(h, "DELETE", "/api/v1/me/cast-sessions", header); w.Code != http.StatusUnauthorized {
			t.Errorf("the end with %s: %d %q, want 401", name, w.Code, w.Body)
		}
	}
	w := do(h, "DELETE", "/api/v1/me/cast-sessions?item="+castFilm, sender)
	if w.Code != http.StatusNoContent || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the end of the film's: %d %q", w.Code, w.Body)
	}
	live("the film's session after its end", film, false)
	refusedWith(t, "the film's pass not traded yet", tradeCastPass(h, pending), http.StatusConflict, "cast_pass_used")
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(episode)); w.Code != http.StatusOK {
		t.Errorf("the episode's session after the film's end: %d %q", w.Code, w.Body)
	}
	if w := do(h, "DELETE", "/api/v1/me/cast-sessions", sender); w.Code != http.StatusNoContent {
		t.Fatalf("the end of all: %d %q", w.Code, w.Body)
	}
	refusedWith(t, "the episode's session after the end of all", do(h, "GET", "/api/v1/cast/session", castHeader(episode)),
		http.StatusUnauthorized, "cast_session_invalid")
	live("another account's session", theirs, true)
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions WHERE user_id = 'sender-1' AND (ended_at IS NULL OR answers IS NOT NULL)`); n != 0 {
		t.Errorf("%d of the sender's sessions go on or keep their answers", n)
	}
	// And a new cast after it.
	live("a new session", castOf(t, h, sender, castFilm), true)
}

// The limit is counted before the work: a pass past it asks the catalog and
// chino-stream nothing.
func TestTheEleventhCastPassAsksNothingUpstream(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	for range store.CastPassesPerMinute {
		mintCastPass(t, h, sender, castFilm)
	}
	cw.up.take()
	asked := cw.kat.questions()
	refusedWith(t, "the 11th pass", send(h, "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", sender, ""), http.StatusTooManyRequests, "cast_pass_limit")
	if got := cw.kat.questions() - asked; got != 0 {
		t.Errorf("the 11th pass asked the catalog %d times", got)
	}
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("the 11th pass went upstream: %+v", got)
	}
}

// 40 mints of one account at once, on two pods with a pool each, make 10
// passes, every round.
func TestCastPassesAreLimitedUnderParallelMints(t *testing.T) {
	cw := newCastWorld(t)
	second, err := store.New(context.Background(), cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	pods := []http.Handler{cw.router(t), cw.routerOn(t, second, cw.up.URL, cw.up.URL)}
	for round := range 3 {
		user := "sender-" + strconv.Itoa(round)
		sender := bearerWith(t, cw.is, user, nil)
		const mints = 40
		codes := make([]int, mints)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range mints {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = send(pods[i%2], "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", sender, "").Code
			}()
		}
		close(start)
		wg.Wait()
		made, limited := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusCreated:
				made++
			case http.StatusTooManyRequests:
				limited++
			}
		}
		if made != store.CastPassesPerMinute || limited != mints-made {
			t.Errorf("round %d: %d made and %d limited, want %d and the rest: %v", round, made, limited, store.CastPassesPerMinute, codes)
		}
		if n := cw.count(t, `SELECT count(*) FROM cast_passes WHERE user_id = $1`, user); n != store.CastPassesPerMinute {
			t.Errorf("round %d: %d passes kept", round, n)
		}
	}
}

// An account has 4 cast sessions at most that have not ended: the 5th
// trade ends the oldest; another account's are not touched.
func TestAnAccountHasFourCastSessionsAtMost(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	theirs := castOf(t, h, bearerWith(t, cw.is, "other-1", nil), castFilm)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	var sessions []string
	for range store.CastSessionsLive + 1 {
		sessions = append(sessions, castOf(t, h, sender, castFilm))
	}
	refusedWith(t, "the oldest session", do(h, "GET", "/api/v1/cast/session", castHeader(sessions[0])), http.StatusUnauthorized, "cast_session_invalid")
	for i, s := range append(sessions[1:], theirs) {
		if w := do(h, "GET", "/api/v1/cast/session", castHeader(s)); w.Code != http.StatusOK {
			t.Errorf("session %d: %d %q", i+1, w.Code, w.Body)
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions WHERE user_id = 'sender-1' AND ended_at IS NULL`); n != store.CastSessionsLive {
		t.Errorf("%d of the sender's sessions go on, want %d", n, store.CastSessionsLive)
	}
}

// Passes of one account traded at once, on two pods with a pool each, leave
// it 4 live sessions, every round.
func TestCastTradesAtOnceLeaveFourSessions(t *testing.T) {
	cw := newCastWorld(t)
	second, err := store.New(context.Background(), cw.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	pods := []http.Handler{cw.router(t), cw.routerOn(t, second, cw.up.URL, cw.up.URL)}
	for round := range 3 {
		user := "sender-" + strconv.Itoa(round)
		sender := bearerWith(t, cw.is, user, nil)
		var passes []string
		for range 8 {
			passes = append(passes, mintCastPass(t, pods[0], sender, castFilm))
		}
		codes := make([]int, len(passes))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, p := range passes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = tradeCastPass(pods[i%2], p).Code
			}()
		}
		close(start)
		wg.Wait()
		for i, c := range codes {
			if c != http.StatusCreated {
				t.Errorf("round %d, trade %d: %d", round, i, c)
			}
		}
		if n := cw.count(t, `SELECT count(*) FROM cast_sessions WHERE user_id = $1 AND ended_at IS NULL`, user); n != store.CastSessionsLive {
			t.Errorf("round %d: %d live sessions, want %d", round, n, store.CastSessionsLive)
		}
	}
}

// The answers a pass carries go with it to the session when it is traded,
// and a session's when it ends; the sweep drops those of a pass gone late
// and of a session run out, and deletes every pass and session made more
// than a day ago, of any account.
func TestCastRowsGoADayAfterAndTheirAnswersSooner(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	answers := func(table, column, v string) int {
		t.Helper()
		return cw.count(t, `SELECT count(*) FROM `+table+` WHERE `+column+` = $1 AND answers IS NOT NULL`, hashOf(v))
	}

	traded := mintCastPass(t, h, sender, castFilm)
	live := castSessionOf(t, h, traded)
	if answers("cast_passes", "pass_hash", traded) != 0 || answers("cast_sessions", "session_hash", live) != 1 {
		t.Errorf("after the trade: the pass keeps its answers, or the session has none")
	}
	ended := castOf(t, h, sender, castFilm)
	do(h, "DELETE", "/api/v1/cast/session", castHeader(ended))
	if answers("cast_sessions", "session_hash", ended) != 0 {
		t.Errorf("an ended session keeps its answers")
	}
	ranOut := castOf(t, h, sender, castE1)
	cw.exec(t, `UPDATE cast_sessions SET expires_at = now() - interval '1 minute' WHERE session_hash = $1`, hashOf(ranOut))
	late, fresh := mintCastPass(t, h, sender, castFilm), mintCastPass(t, h, sender, castFilm)
	cw.exec(t, `UPDATE cast_passes SET created_at = created_at - interval '61 seconds' WHERE pass_hash = $1`, hashOf(late))
	oldPass := mintCastPass(t, h, bearerWith(t, cw.is, "other-1", nil), castFilm)
	old := castSessionOf(t, h, mintCastPass(t, h, bearerWith(t, cw.is, "other-1", nil), castFilm))
	cw.exec(t, `UPDATE cast_passes SET created_at = created_at - interval '25 hours' WHERE user_id = 'other-1'`)
	cw.exec(t, `UPDATE cast_sessions SET created_at = created_at - interval '25 hours', expires_at = expires_at - interval '25 hours'
		WHERE session_hash = $1`, hashOf(old))
	passes, sessions := cw.count(t, `SELECT count(*) FROM cast_passes`), cw.count(t, `SELECT count(*) FROM cast_sessions`)

	n, err := cw.st.SweepCast(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || cw.count(t, `SELECT count(*) FROM cast_passes`) != passes-2 || cw.count(t, `SELECT count(*) FROM cast_sessions`) != sessions-1 {
		t.Errorf("the sweep deleted %d rows, want the 2 passes and the session of a day ago", n)
	}
	if cw.count(t, `SELECT count(*) FROM cast_passes WHERE pass_hash = $1`, hashOf(oldPass)) != 0 ||
		cw.count(t, `SELECT count(*) FROM cast_sessions WHERE session_hash = $1`, hashOf(old)) != 0 {
		t.Errorf("a row of a day ago is kept")
	}
	if answers("cast_passes", "pass_hash", late) != 0 || answers("cast_sessions", "session_hash", ranOut) != 0 {
		t.Errorf("a late pass or a session run out keeps its answers")
	}
	if answers("cast_passes", "pass_hash", fresh) != 1 || answers("cast_sessions", "session_hash", live) != 1 {
		t.Errorf("a pass in time or a live session lost its answers")
	}
	if w := do(h, "GET", "/api/v1/cast/items/"+castFilm, castHeader(live)); w.Code != http.StatusOK || answerOf(t, w)["id"] != castFilm {
		t.Errorf("the live session's detail after the sweep: %d %q", w.Code, w.Body)
	}
	refusedWith(t, "the late pass after the sweep", tradeCastPass(h, late), http.StatusGone, "cast_pass_expired")
	if w := tradeCastPass(h, fresh); w.Code != http.StatusCreated {
		t.Errorf("the pass in time after the sweep: %d %q", w.Code, w.Body)
	}
}

// The upstream pass of a session is good for minutes, not for the session:
// one value within a window, another in the next, each running out at the
// end of the window after its own, the session's end where that is sooner.
// An ended session gets no pass, so the last one it was handed runs out
// within two windows of its end.
func TestACastSessionsUpstreamPassIsGoodForMinutes(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "sender-1", nil)
	session := castOf(t, h, sender, castFilm)
	cw.up.take()
	master := func(session string) string {
		t.Helper()
		if w := do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
			t.Fatalf("the master: %d %q", w.Code, w.Body)
		}
		got := cw.up.take()
		if len(got) != 1 {
			t.Fatalf("upstream got %+v", got)
		}
		return got[0].pass
	}

	t0 := pinCastClock(t, time.Now().Truncate(castWindow).Add(time.Minute))
	first := master(session)
	pinCastClock(t, t0.Add(castWindow-2*time.Minute))
	if again := master(session); again != first {
		t.Errorf("two requests of one window went upstream with two passes")
	}
	if end := passEnd(t, first); end.Sub(t0) > 2*castWindow || end.Sub(t0) < castWindow {
		t.Errorf("a pass minted at %s runs out at %s, want within %s to %s", t0, end, castWindow, 2*castWindow)
	}
	stopped := pinCastClock(t, t0.Add(castWindow))
	next := master(session)
	if next == first || !passEnd(t, next).Equal(passEnd(t, first).Add(castWindow)) {
		t.Errorf("the next window's pass runs out at %s, want %s", passEnd(t, next), passEnd(t, first).Add(castWindow))
	}

	if w := do(h, "DELETE", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %q", w.Code, w.Body)
	}
	pinCastClock(t, stopped.Add(time.Minute))
	refusedWith(t, "the master after the stop", do(h, "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)),
		http.StatusUnauthorized, "cast_session_invalid")
	if got := cw.up.take(); len(got) != 0 {
		t.Errorf("an ended session went upstream: %+v", got)
	}
	if end := passEnd(t, next); end.Sub(stopped) > 2*castWindow {
		t.Errorf("the last pass of an ended session runs out %s after its end, want %s at most", end.Sub(stopped), 2*castWindow)
	}

	// A session that ends sooner than the window: its pass runs out with it.
	soon := castOf(t, h, sender, castFilm)
	cw.up.take()
	cw.exec(t, `UPDATE cast_sessions SET expires_at = now() + interval '3 minutes' WHERE session_hash = $1`, hashOf(soon))
	pinCastClock(t, time.Now())
	ends, err := time.Parse(time.RFC3339, answerOf(t, do(h, "GET", "/api/v1/cast/session", castHeader(soon)))["expires_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if end := passEnd(t, master(soon)); !end.Equal(ends) {
		t.Errorf("the pass of a session ending at %s runs out at %s", ends, end)
	}
}

// Every route under /api/v1/cast is one of these: the four of the session
// itself, and the rest of one title, each held to it by castTitle or
// castOwned (TestACastSessionIsForItsTitleAlone walks them). A route added
// under /api/v1/cast has to be named here.
func TestEveryCastRouteIsNamed(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	ofTheSession := []string{"POST /api/v1/cast/session", "GET /api/v1/cast/session", "DELETE /api/v1/cast/session", "POST /api/v1/cast/play/events"}
	ofATitle := []string{
		"GET /api/v1/cast/items/{id}", "GET /api/v1/cast/items/{id}/subtitles", "GET /api/v1/cast/items/{id}/segments",
		"GET /api/v1/cast/items/{id}/progress", "POST /api/v1/cast/items/{id}/progress",
		"GET /api/v1/cast/items/{id}/poster", "GET /api/v1/cast/items/{id}/backdrop",
		"GET /api/v1/cast/items/{id}/play", "GET /api/v1/cast/items/{id}/play/info", "GET /api/v1/cast/items/{id}/play/master.m3u8",
		"GET /api/v1/cast/items/{id}/play/{quality:" + castQuality + "}/index.m3u8",
		"GET /api/v1/cast/items/{id}/play/{quality:" + castQuality + "}/init.mp4",
		"GET /api/v1/cast/items/{id}/play/{quality:" + castQuality + "}/{seg:[0-9]+}.m4s",
		"GET /api/v1/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/index.m3u8",
		"GET /api/v1/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/init.mp4",
		"GET /api/v1/cast/items/{id}/play/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s",
		"GET /api/v1/cast/items/{id}/play/{rendId:[va][0-9]+}/playlist.m3u8",
		"GET /api/v1/cast/items/{id}/play/{rendId:[va][0-9]+}/iframes.m3u8",
		"GET /api/v1/cast/items/{id}/play/{rendId:[va][0-9]+}/init.mp4",
		"GET /api/v1/cast/items/{id}/play/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s",
		"GET /api/v1/cast/items/{id}/play/{rendId:s[0-9]+}/playlist.m3u8",
		"GET /api/v1/cast/items/{id}/play/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt",
		"GET /api/v1/cast/items/{id}/play/trickplay/thumbnails.vtt",
		"GET /api/v1/cast/items/{id}/play/trickplay/sprite-{n:[0-9]+}.jpg",
		"GET /api/v1/cast/items/{id}/play/subtitles/{streamIndex:[0-9]+}.vtt",
		"GET /api/v1/cast/play/subs/{id}.vtt", "GET /api/v1/cast/play/subs/{id}.ass",
	}
	for _, ext := range []string{"ttf", "otf", "ttc", "woff", "woff2", "bin"} {
		ofATitle = append(ofATitle, "GET /api/v1/cast/play/fonts/{id}."+ext)
	}
	var got []string
	err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/api/v1/cast/") {
			got = append(got, method+" "+route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(ofTheSession), ofATitle...)
	slices.Sort(got)
	slices.Sort(want)
	for _, r := range got {
		if !slices.Contains(want, r) {
			t.Errorf("a cast route no test names: %s", r)
		}
	}
	for _, r := range want {
		if !slices.Contains(got, r) {
			t.Errorf("a cast route named here is not registered: %s", r)
		}
	}
	for _, r := range ofATitle {
		if !strings.Contains(r, "{id}") {
			t.Errorf("%s names no title", r)
		}
	}
	// Each of a title's routes is one castRoutesOfATitle walks, which the
	// tests of the title check hold.
	walked := map[string]bool{}
	for _, rt := range castRoutesOfATitle(t, h) {
		walked[rt[0]+" "+rt[1]] = true
	}
	for _, r := range ofATitle {
		if !walked[r] {
			t.Errorf("%s is not walked by the tests of the title check", r)
		}
	}
}
