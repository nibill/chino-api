package http

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// What of a cast session's answer goes to the TV as it comes is the
// route's to say, not upstream's (castKind): a text route's answer is always
// cleaned, a route of bytes passes only its own types and watches them for
// the pass, and no header holds it.

// castTextRoutes are the routes of the title film whose answer is text,
// each as a request.
var castTextRoutes = []string{
	"/api/v1/cast/items/film/play/info",
	"/api/v1/cast/items/film/play/master.m3u8",
	"/api/v1/cast/items/film/play/high/index.m3u8",
	"/api/v1/cast/items/film/play/audio/1/index.m3u8",
	"/api/v1/cast/items/film/play/v0/playlist.m3u8",
	"/api/v1/cast/items/film/play/v0/iframes.m3u8",
	"/api/v1/cast/items/film/play/s0/playlist.m3u8",
	"/api/v1/cast/items/film/play/s0/seg-00001.vtt",
	"/api/v1/cast/items/film/play/trickplay/thumbnails.vtt",
	"/api/v1/cast/items/film/play/subtitles/2.vtt",
	"/api/v1/cast/play/subs/sub-film.vtt",
	"/api/v1/cast/play/subs/sub-film.ass",
	"/api/v1/cast/play/subs/pgs-film.ass",
}

// castOriginOf is an origin whose answer to every request is what serve
// says; serve is the test's to change between requests.
type castSwitch struct {
	mu    sync.Mutex
	serve func(w http.ResponseWriter, r *http.Request)
}

func (s *castSwitch) set(f func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serve = f
}

func (s *castSwitch) answer(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	f := s.serve
	s.mu.Unlock()
	f(w, r)
}

// typed answers every request with body(r) as the type typ.
func typed(typ string, body func(r *http.Request) []byte) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", typ)
		_, _ = w.Write(body(r))
	}
}

func playlistBody(r *http.Request) []byte { return []byte(castPlaylistOf(r)) }

// bitmapBytes is n bytes of a file no piece of a pass is in: control bytes.
func bitmapBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 31)
	}
	return b
}

// A text route's answer is held and cleaned whatever type upstream gives
// it: a playlist answered as a segment's, a picture's, a font's, a PLS, an
// ASX, an MPD or a bitmap subtitle's type reaches the TV cleaned. One over
// what is held of it is 502.
func TestACastTextRouteIsCleanedWhateverItsType(t *testing.T) {
	cw := newCastWorld(t)
	sw := &castSwitch{}
	origin := newCastOrigin(t, sw.answer)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), "film")
	origin.take()
	for _, typ := range []string{"video/mp2t", "image/jpeg", "font/ttf", "audio/x-scpls", "video/vnd.mpeg.dash.mpd", "video/x-ms-asf", "application/pgs"} {
		sw.set(typed(typ, playlistBody))
		for _, path := range castTextRoutes {
			w := do(h, "GET", path, castHeader(session))
			pass := passOf(t, path, origin.take())
			if w.Code != http.StatusOK || w.Body.String() != castCleanPlaylist || holdsPass(w.Body.String(), pass) {
				t.Errorf("%s answered as %s: %d %q, want it cleaned", path, typ, w.Code, w.Body)
			}
		}
	}
	sw.set(typed("video/mp2t", func(*http.Request) []byte { return bitmapBytes(maxHeld + 1) }))
	for _, path := range castTextRoutes {
		w := do(h, "GET", path, castHeader(session))
		origin.take()
		if w.Code != http.StatusBadGateway {
			t.Errorf("%s answered with %d bytes: %d, want 502", path, maxHeld+1, w.Code)
		}
	}
}

// No header of any cast route's answer holds the upstream pass, bare,
// percent-encoded once or twice or character by character, whatever header
// upstream echoes it in, on a 200 and a 304; a header that holds none of it
// goes on.
func TestNoHeaderOfACastRouteHoldsThePass(t *testing.T) {
	cw := newCastWorld(t)
	echo := func(w http.ResponseWriter, r *http.Request) {
		q, p := r.URL.RawQuery, r.URL.Query().Get("stream")
		if r.URL.Query().Get("plain") != "" {
			w.Header().Set("ETag", `"plain"`)
		} else {
			w.Header().Set("ETag", `"`+q+`"`)
		}
		every := ""
		for _, c := range []byte(p) {
			every += "%" + strings.ToUpper(string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15]))
		}
		for name, v := range map[string]string{
			"Link": "<v0/playlist.m3u8?" + q + ">; rel=next", "Location": "/x?" + q, "Content-Location": "/x?" + q,
			"Last-Modified": p, "Expires": url.QueryEscape(q), "Vary": every, "X-Echo": url.QueryEscape(url.QueryEscape(q)),
			"Set-Cookie": "s=" + p, "Retry-After": p,
		} {
			w.Header().Set(name, v)
		}
		w.Header().Set("Trailer", "X-Tail")
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, castSegment)
		w.Header().Set("X-Tail", p)
	}
	origin := newCastOrigin(t, echo)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), "film")
	origin.take()
	clean := func(what string, w *httptest.ResponseRecorder, pass string) {
		t.Helper()
		for name, vs := range w.Result().Header {
			for _, v := range vs {
				for d, i := v, 0; i < 4; i++ {
					if holdsPass(d, pass) {
						t.Errorf("%s: the header %s holds the pass: %q", what, name, v)
						break
					}
					d, _ = url.PathUnescape(d)
				}
			}
		}
		for name, vs := range w.Result().Trailer {
			for _, v := range vs {
				if holdsPass(v, pass) {
					t.Errorf("%s: the trailer %s holds the pass", what, name)
				}
			}
		}
	}
	routes := castRoutesOfATitle(t, h)
	for _, rt := range routes {
		path := castPathOf(rt[1], "film")
		for _, header := range []http.Header{castHeader(session), {"Authorization": {"Cast " + session}, "If-None-Match": {`"x"`}}} {
			w := do(h, rt[0], path, header)
			for _, g := range origin.take() {
				clean(rt[0]+" "+path, w, g.URL.Query().Get("stream"))
			}
		}
	}
	for _, path := range []string{"/api/v1/cast/items/film/play/master.m3u8?plain=1", "/api/v1/cast/items/film/play/v0/seg-00001.m4s?plain=1"} {
		w := do(h, "GET", path, castHeader(session))
		origin.take()
		if w.Header().Get("ETag") != `"plain"` {
			t.Errorf("%s: ETag %q, want upstream's, which holds no pass", path, w.Header().Get("ETag"))
		}
	}
}

// The rule of the types a route of bytes passes as it comes, by itself:
// whatever ProxyStream's servedType does before it, an SVG, an XML, a
// playlist and JSON are not passed.
func TestTheTypesACastAnswerPassesUntouched(t *testing.T) {
	for _, c := range []struct {
		typ                 string
		media, bitmap, font bool
	}{
		{"video/mp4", true, false, false},
		{"video/MP2T", true, false, false},
		{"audio/mp4", true, false, false},
		{"image/jpeg", true, false, false},
		{"font/ttf", true, false, true},
		{"font/woff2", true, false, true},
		{"image/svg+xml", false, false, false},
		{"image/svg", false, false, false},
		{"video/x+xml", false, false, false},
		{"video/x+json", false, false, false},
		{"font/x+xml", false, false, false},
		{"audio/x-mpegurl", false, false, false},
		{"audio/mpegurl", false, false, false},
		{"application/vnd.apple.mpegurl", false, false, false},
		{"application/json", false, false, false},
		{"text/vtt", false, false, false},
		{"text/plain", false, false, false},
		{"application/pgs", false, true, false},
		{"application/x-vobsub", false, true, false},
		{"application/dvb-subtitles", false, true, false},
		{"application/dvb-subtitles; charset=utf-8", false, true, false},
		{"application/octet-stream", false, false, true},
		{"multipart/byteranges; boundary=x", false, false, false},
		{"", false, false, false},
		{"not a type;;", false, false, false},
	} {
		if got := castPassedOn(c.typ); got != c.media {
			t.Errorf("castPassedOn(%q) = %v", c.typ, got)
		}
		if got := castBitmapSubtitle(c.typ); got != c.bitmap {
			t.Errorf("castBitmapSubtitle(%q) = %v", c.typ, got)
		}
		if got := castFontType(c.typ); got != c.font {
			t.Errorf("castFontType(%q) = %v", c.typ, got)
		}
	}
}

// A bitmap subtitle and a font are files of bytes: on their own routes,
// answered as their own types, they pass to the TV as they come, of any
// size. Which of a title's subtitles is a bitmap's is what the catalog
// recorded at the mint, not what upstream says: a text subtitle's route
// answered as a bitmap's is still text, cleaned, and held to the limit;
// a bitmap's route answered as text is cleaned too. A file that holds the
// pass is not passed on: 502, or cut off once bytes of it went out. A range
// of a file does not go upstream.
func TestABitmapSubtitleAndAFontPassAsBytes(t *testing.T) {
	cw := newCastWorld(t)
	sw := &castSwitch{}
	origin := newCastOrigin(t, sw.answer)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), "film")
	origin.take()
	if n := cw.count(t, `SELECT count(*) FROM cast_sessions WHERE bitmap_subtitle_ids = ARRAY['pgs-film']`); n != 1 {
		t.Fatalf("the session recorded %d bitmap subtitles of the title's, want pgs-film", n)
	}

	big := bitmapBytes(3*maxHeld + 17)
	for path, typ := range map[string]string{
		"/api/v1/cast/play/subs/pgs-film.vtt":      "application/pgs",
		"/api/v1/cast/play/fonts/font-film.ttf":    "font/ttf",
		"/api/v1/cast/play/fonts/font-film.bin":    "application/octet-stream",
		"/api/v1/cast/play/fonts/font-film.otf":    "font/otf",
		"/api/v1/cast/items/film/play/v0/init.mp4": "video/mp4",
	} {
		sw.set(typed(typ, func(*http.Request) []byte { return big }))
		header := castHeader(session)
		header.Set("Range", "bytes=0-99")
		w := do(h, "GET", path, header)
		got := origin.take()
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), big) {
			t.Errorf("%s, %d bytes of %s: %d, %d bytes", path, len(big), typ, w.Code, w.Body.Len())
		}
		if len(got) == 1 && got[0].Header.Get("Range") != "" && !strings.Contains(path, "/play/v0/") {
			t.Errorf("%s: the range went upstream", path)
		}
	}

	// What upstream claims does not make a route a file's.
	sw.set(typed("application/pgs", func(*http.Request) []byte { return big }))
	if w := do(h, "GET", "/api/v1/cast/play/subs/sub-film.vtt", castHeader(session)); w.Code != http.StatusBadGateway {
		t.Errorf("a text subtitle of %d bytes answered as a bitmap's: %d, want 502", len(big), w.Code)
	}
	origin.take()
	for _, path := range []string{"/api/v1/cast/play/subs/sub-film.vtt", "/api/v1/cast/play/subs/pgs-film.vtt", "/api/v1/cast/play/fonts/font-film.ttf"} {
		for _, typ := range []string{"application/pgs", "text/vtt", "application/vnd.apple.mpegurl", "text/html"} {
			sw.set(typed(typ, playlistBody))
			w := do(h, "GET", path, castHeader(session))
			pass := passOf(t, path, origin.take())
			// Passed as a file, watched: a bitmap's route answered as a
			// bitmap's, a font's answered as what ProxyStream makes
			// application/octet-stream of (text/html).
			passed := strings.Contains(path, "/pgs-") && typ == "application/pgs" || strings.Contains(path, "/fonts/") && typ == "text/html"
			switch {
			case holdsPass(w.Body.String(), pass):
				t.Errorf("%s answered as %s holding the pass: %d, the pass went out", path, typ, w.Code)
			case passed && w.Code != http.StatusBadGateway:
				t.Errorf("%s answered as %s holding the pass: %d, want 502", path, typ, w.Code)
			case !passed && (w.Code != http.StatusOK || w.Body.String() != castCleanPlaylist):
				t.Errorf("%s answered as %s holding the pass: %d %q, want it cleaned", path, typ, w.Code, w.Body)
			}
		}
	}

	// The pass deep in a file, after bytes of it went out: the TV's
	// answer is cut off, and none of the pass is in what it got.
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	for path, typ := range map[string]string{"/api/v1/cast/play/subs/pgs-film.vtt": "application/pgs", "/api/v1/cast/play/fonts/font-film.bin": "application/octet-stream",
		"/api/v1/cast/items/film/play/v0/seg-00001.m4s": "video/mp4"} {
		sw.set(typed(typ, func(r *http.Request) []byte {
			return append(append(bitmapBytes(1<<20), r.URL.Query().Get("stream")...), bitmapBytes(1<<10)...)
		}))
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header = castHeader(session)
		resp, err := srv.Client().Do(req)
		pass := passOf(t, path, origin.take())
		if err != nil {
			continue // cut off before the header: nothing went out
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK || holdsPass(string(body), pass) || bytes.Contains(body, []byte(pass[:8])) {
			t.Errorf("%s holding the pass after 1 MiB: %d, %d bytes, %v; want it cut off without the pass", path, resp.StatusCode, len(body), err)
		}
	}
}

// A text answer that holds the pass in a form the cleaning can't take out,
// each of its characters percent-encoded, once or twice, is 502; one that
// quotes it as it is goes out cleaned.
func TestACastAnswerHoldingThePassEncodedIsRefused(t *testing.T) {
	cw := newCastWorld(t)
	sw := &castSwitch{}
	origin := newCastOrigin(t, sw.answer)
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), "film")
	origin.take()
	every := func(p string) string {
		var b strings.Builder
		for _, c := range []byte(p) {
			b.WriteString("%" + strings.ToUpper(string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15])))
		}
		return b.String()
	}
	for name, quote := range map[string]func(string) string{
		"each character encoded":       every,
		"each character encoded twice": func(p string) string { return url.QueryEscape(every(p)) },
		"its signature encoded":        func(p string) string { u, s, _ := strings.Cut(p, "."); return u[:4] + "x" + every(s) },
		"its user part encoded, inside": func(p string) string {
			u, _, _ := strings.Cut(p, ".")
			return "/x?next=" + url.QueryEscape("a="+every(u))
		},
	} {
		sw.set(typed("application/vnd.apple.mpegurl", func(r *http.Request) []byte {
			return []byte("#EXTM3U\n#EXT-X-SESSION-DATA:DATA-ID=\"k\",VALUE=\"" + quote(r.URL.Query().Get("stream")) + "\"\n")
		}))
		w := do(h, "GET", "/api/v1/cast/items/film/play/master.m3u8", castHeader(session))
		origin.take()
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "EXTM3U") {
			t.Errorf("a playlist holding the pass, %s: %d %q, want 502", name, w.Code, w.Body)
		}
	}
}

// castWriter's watch of what it passes, by itself: a file written in small
// pieces goes out whole and in order, the last bytes held back until the
// end; a pass written across two writes is caught at the second, and no
// byte of it is out by then.
func TestACastWriterHoldsBackWhatCouldBeAPieceOfThePass(t *testing.T) {
	pass := "c2VuZGVyLTE7Y2FzdD0xfDE3OTcyMDMwMzI.ILEpxumM_DeOCMwm4cWMjkXutK_jcn6lTyHHuIiGU8A"
	file := bitmapBytes(10_000)
	rec := httptest.NewRecorder()
	c := newCastWriter(rec, pass, castBitmapSubtitle)
	c.Header().Set("Content-Type", "application/pgs")
	c.WriteHeader(http.StatusOK)
	for i := 0; i < len(file); i += 7 {
		if _, err := c.Write(file[i:min(i+7, len(file))]); err != nil {
			t.Fatal(err)
		}
	}
	c.finish()
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), file) {
		t.Fatalf("a file in pieces of 7: %d, %d bytes, want it whole", rec.Code, rec.Body.Len())
	}

	user, sig, _ := strings.Cut(pass, ".")
	for _, piece := range []string{user, sig} {
		for _, cut := range []int{1, len(piece) / 2, len(piece) - 1} {
			rec := httptest.NewRecorder()
			c := newCastWriter(rec, pass, castBitmapSubtitle)
			c.Header().Set("Content-Type", "application/pgs")
			c.WriteHeader(http.StatusOK)
			if _, err := c.Write(append(bitmapBytes(500), piece[:cut]...)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write(append([]byte(piece[cut:]), bitmapBytes(500)...)); err == nil {
				t.Errorf("%.6s… cut at %d: the write that completes it was taken", piece, cut)
			}
			func() {
				defer func() { _ = recover() }()
				c.finish()
			}()
			if bytes.Contains(rec.Body.Bytes(), []byte(piece[:cut])) {
				t.Errorf("%.6s… cut at %d: its first %d bytes went out", piece, cut, cut)
			}
		}
	}
}
