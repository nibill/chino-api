package http

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
)

// recordedCastPass is the upstream pass MintCast makes of the session 7 of
// sender-1, a person of the library films capped at 12, for castFilm, with
// the tests' key (signingKey), running out at 2100-01-01. It was checked
// against chino-stream's own verifier at e36d558b (internal/auth,
// Signer.VerifyPass and Pass.MayServe, out of this tree): it verifies, holds
// the pass to castFilm, and opens castOther not.
const recordedCastPass = "c2VuZGVyLTE7Y2FzdD03O2l0ZW09MGYwMDAwMDAtMDAwMC00MDAwLTgwMDAtMDAwMDAwMDAwMDAxO2xpYnJhcmllcz1maWxtczttYXhfcmF0aW5nPTEyfDQxMDI0NDQ4MDA." +
	"Ez93duixdTaqNvsvFL1ETC3IETgnWo4WCneEi1PARdI"

// The user part of recordedCastPass, as chino-stream's README spells a cast
// session's: the sender, ;cast= and the session, ;item= and the title right
// after it, the sender's marks, the cap last.
const recordedCastUser = "sender-1;cast=7;item=" + castFilm + ";libraries=films;max_rating=12"

// A session's upstream pass is the recorded one, byte for byte: the item
// mark spelt ;item=, right after the session, before the marks, the cap last.
// chino-stream's verifier (the copy, streamVerifyPass) holds it to its title
// alone.
func TestACastSessionsPassIsTheRecordedOne(t *testing.T) {
	signer, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	twelve := 12
	pass, err := signer.MintCast("sender-1", 7, castFilm, auth.Rights{Libraries: []string{"films"}, MaxRating: &twelve}, time.Unix(4102444800, 0))
	if err != nil || pass != recordedCastPass {
		t.Fatalf("the pass %q %v, want the recorded %q", pass, err, recordedCastPass)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(pass[:strings.IndexByte(pass, '.')])
	if string(payload) != recordedCastUser+"|4102444800" {
		t.Errorf("its user part %q", payload)
	}
	p, err := streamVerifyPass(streamKey(), pass)
	if err != nil || !p.Held || p.Item != castFilm || !p.mayServe(castFilm) || p.mayServe(castOther) || p.mayServe(strings.ToUpper(castFilm)) {
		t.Errorf("chino-stream's verifier reads %+v %v, want it held to %s alone", p, err, castFilm)
	}
}

// The pass a session's requests go upstream with carries the session's
// title: ;item=<id> right after ;cast=<session>, before the sender's marks,
// the cap last. With it chino-stream answers its title, and refuses another
// title's routes, a subtitle and a font of another title's among them, 403;
// another session's for another title opens that one alone.
func TestACastSessionsPassCarriesItsTitlesMark(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	sender := bearerWith(t, cw.is, "kid-1", 12)
	at := pinCastClock(t, time.Now().Truncate(castWindow).Add(time.Minute))
	for _, c := range []struct{ title, other string }{{castFilm, castOther}, {castE1, castFilm}} {
		session := castOf(t, h, sender, c.title)
		id := cw.count(t, `SELECT max(id) FROM cast_sessions`)
		cw.up.take()
		if w := do(h, "GET", "/api/v1/cast/items/"+c.title+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
			t.Fatalf("the master: %d %q", w.Code, w.Body)
		}
		got := cw.up.take()
		if len(got) != 1 || got[0].pass == "" {
			t.Fatalf("upstream got %+v", got)
		}
		pass := got[0].pass
		payload, _ := base64.RawURLEncoding.DecodeString(pass[:strings.IndexByte(pass, '.')])
		want := "kid-1;cast=" + strconv.Itoa(id) + ";item=" + c.title + ";max_rating=12|" + strconv.FormatInt(castPassUntil(at, time.Now().Add(time.Hour)).Unix(), 10)
		if string(payload) != want {
			t.Errorf("the upstream pass's user part %q, want %q", payload, want)
		}
		p, err := streamVerifyPass(streamKey(), pass)
		if err != nil || p.Item != c.title || !p.mayServe(c.title) || p.mayServe(c.other) {
			t.Errorf("chino-stream's verifier reads %+v %v", p, err)
		}
		for path, code := range map[string]int{
			"/api/play/" + c.title + "/master.m3u8":                          http.StatusOK,
			"/api/play/" + c.title + "/v0/seg-00001.m4s":                     http.StatusOK,
			"/api/play/subs/sub-" + c.title + ".vtt":                         http.StatusOK,
			"/api/play/" + c.other + "/master.m3u8":                          http.StatusForbidden,
			"/api/play/" + c.other + "/v0/seg-00001.m4s":                     http.StatusForbidden,
			"/api/play/" + strings.ToUpper(c.title) + "/info":                http.StatusForbidden,
			"/api/play/subs/sub-" + c.other + ".vtt":                         http.StatusForbidden,
			"/api/play/fonts/font-" + c.other + ".ttf":                       http.StatusForbidden,
			"/api/play/" + c.other + "/extras/" + castExtra + "/master.m3u8": http.StatusForbidden,
		} {
			req, _ := http.NewRequest("GET", cw.up.URL+path, nil)
			req.Header.Set("Authorization", "Stream "+pass)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != code || code == http.StatusForbidden && !strings.Contains(string(body), "another title") {
				t.Errorf("chino-stream asked %s with the pass: %d %q, want %d", path, resp.StatusCode, body, code)
			}
		}
		cw.up.take()
	}
}

// A cast pass is asked for a title by the catalog's id alone, a lower-case
// UUID, as chino-stream compares it: any other id, one a sender could have
// chosen, is 400 cast_item_invalid when the pass is asked for, before the
// catalog is asked anything and before anything is signed or kept, for a
// capped sender as for any.
func TestACastPassForAnIdOfAnotherShapeIsRefused(t *testing.T) {
	cw := newCastWorld(t)
	h := cw.router(t)
	for _, sender := range []http.Header{bearerWith(t, cw.is, "sender-1", nil), bearerWith(t, cw.is, "kid-1", 12)} {
		for _, id := range []string{
			strings.ToUpper(castFilm),
			"0F000000-0000-4000-8000-000000000001",
			"%30f000000-0000-4000-8000-000000000001",
			"%30%66000000-0000-4000-8000-000000000001",
			castFilm + ";max_rating=99",
			castFilm + "%3Bitem=" + castOther,
			castFilm[:35] + ";",
			castFilm[:35] + "|",
			castFilm + "%7C1",
			castFilm + "0",
			castFilm[:35],
			castFilm + castFilm,
			"film",
		} {
			asked := cw.kat.questions()
			cw.up.take()
			w := send(h, "POST", "/api/v1/me/items/"+id+"/cast-pass", sender, "")
			refusedWith(t, "a cast pass for "+id, w, http.StatusBadRequest, "cast_item_invalid")
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: Cache-Control %q", id, w.Header().Get("Cache-Control"))
			}
			if n := cw.kat.questions() - asked; n != 0 {
				t.Errorf("%s: the catalog was asked %d times", id, n)
			}
			if got := cw.up.take(); len(got) != 0 {
				t.Errorf("%s: went upstream: %+v", id, got)
			}
		}
	}
	if n := cw.count(t, `SELECT count(*) FROM cast_passes`); n != 0 {
		t.Errorf("%d passes made for ids of another shape", n)
	}
	// The catalog's id itself is taken.
	if pass := mintCastPass(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm); pass == "" {
		t.Errorf("no pass for the catalog's id")
	}
}

// A catalog that answers for an id spelt otherwise than it was asked gets no
// pass made of its answer: the session's title is spelt one way.
func TestACastPassOfAnAnswerForAnotherIdIsRefused(t *testing.T) {
	kat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+strings.ToUpper(castFilm)+`","type":"movie","title":"Title"}`)
	}))
	t.Cleanup(kat.Close)
	st, dsn := testStoreAt(t)
	cw := &castWorld{st: st, dsn: dsn, is: newIssuer(t), kat: &castCatalog{Server: kat}, up: newCastUpstream(t)}
	h := cw.router(t)
	refusedWith(t, "a pass of an answer for another id", send(h, "POST", "/api/v1/me/items/"+castFilm+"/cast-pass", bearerWith(t, cw.is, "sender-1", nil), ""),
		http.StatusBadGateway, "catalog_unavailable")
	if n := cw.count(t, `SELECT count(*) FROM cast_passes`); n != 0 {
		t.Errorf("%d passes made", n)
	}
}

// scrape is the value of the counter line of /metrics that starts with
// series; 0 for none.
func scrape(t *testing.T, h http.Handler, series string) float64 {
	t.Helper()
	w := do(h, "GET", "/metrics", nil)
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	return 0
}

// An answer not passed on, or one the pass was taken out of, is logged with
// its route and its session, never the pass, and counted by route and
// reason: a text answer that holds it in a form that can't be taken out,
// one cleaned of it, a header that held it, a picture that held it, a
// passed-through answer that came encoded, and upstream's refusal of the
// pass, which the TV gets as 502.
func TestACastAnswerNotPassedOnIsLoggedAndCounted(t *testing.T) {
	cw := newCastWorld(t)
	var (
		mu    sync.Mutex
		serve func(w http.ResponseWriter, r *http.Request)
	)
	origin := newCastOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := serve
		mu.Unlock()
		f(w, r)
	})
	set := func(f func(w http.ResponseWriter, r *http.Request)) {
		mu.Lock()
		serve = f
		mu.Unlock()
	}
	h := cw.routerOn(t, cw.st, origin.URL, origin.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	id := cw.count(t, `SELECT max(id) FROM cast_sessions`)
	origin.take()
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	every := func(p string) string {
		var b strings.Builder
		for _, c := range []byte(p) {
			b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(c)|0x100, 16)[1:]))
		}
		return b.String()
	}
	const (
		master = "/api/v1/cast/items/{id}/play/master.m3u8"
		info   = "/api/v1/cast/items/{id}/play/info"
		seg    = "/api/v1/cast/items/{id}/play/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s"
		poster = "/api/v1/cast/items/{id}/poster"
	)
	for _, c := range []struct {
		what, path, route, series string
		code                      int
		serve                     func(w http.ResponseWriter, r *http.Request)
	}{
		{"a text that holds the pass encoded", "/api/v1/cast/items/" + castFilm + "/play/master.m3u8", master,
			`chino_api_cast_answers_refused_total{reason="pass",route="` + master + `"}`, http.StatusBadGateway,
			typed("application/vnd.apple.mpegurl", func(r *http.Request) []byte { return []byte("#EXTM3U\n#X:" + every(upstreamPassOf(r)) + "\n") })},
		{"a text cleaned of the pass", "/api/v1/cast/items/" + castFilm + "/play/info", info,
			`chino_api_cast_pass_cleaned_total{route="` + info + `",where="body"}`, http.StatusOK,
			typed("application/json", func(r *http.Request) []byte {
				return []byte(`{"master":"master.m3u8?stream=` + upstreamPassOf(r) + `"}`)
			})},
		{"a header that held the pass", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s", seg,
			`chino_api_cast_pass_cleaned_total{route="` + seg + `",where="header"}`, http.StatusOK,
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"`+upstreamPassOf(r)+`"`)
				typed("video/mp4", func(*http.Request) []byte { return []byte(castSegment) })(w, r)
			}},
		{"a picture that holds the pass", "/api/v1/cast/items/" + castFilm + "/poster", poster,
			`chino_api_cast_answers_refused_total{reason="pass",route="` + poster + `"}`, http.StatusBadGateway,
			typed("image/jpeg", func(r *http.Request) []byte { return []byte("jpeg " + upstreamPassOf(r)) })},
		{"a segment encoded", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s", seg,
			`chino_api_cast_answers_refused_total{reason="encoded",route="` + seg + `"}`, http.StatusBadGateway,
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				typed("video/mp4", func(*http.Request) []byte { return []byte(castSegment) })(w, r)
			}},
		{"upstream's refusal of the pass", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s", seg,
			`chino_api_cast_answers_refused_total{reason="upstream_refused",route="` + seg + `"}`, http.StatusBadGateway,
			func(w http.ResponseWriter, r *http.Request) { http.Error(w, "missing bearer", http.StatusUnauthorized) }},
	} {
		set(c.serve)
		before := scrape(t, h, c.series)
		logged.Reset()
		header := castHeader(session)
		header.Set("Range", "bytes=0-")
		w := do(h, "GET", c.path, header)
		pass := passOf(t, c.what, origin.take())
		if w.Code != c.code || holdsPass(w.Body.String(), pass) || holdsPass(w.Header().Get("ETag"), pass) {
			t.Errorf("%s: %d %q, want %d without the pass", c.what, w.Code, w.Body, c.code)
		}
		if got := scrape(t, h, c.series) - before; got != 1 {
			t.Errorf("%s: counted %v times, want once as %s", c.what, got, c.series)
		}
		line := logged.String()
		if !strings.Contains(line, "route="+c.route) || !regexp.MustCompile(`cast_session=`+strconv.Itoa(id)+`\b`).MatchString(line) || holdsPass(line, pass) {
			t.Errorf("%s: the log %q, want the route %s and the session %d, without the pass", c.what, line, c.route, id)
		}
	}
	// The session goes on: upstream's refusal is no end of it.
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusOK {
		t.Errorf("the session after upstream's refusal: %d", w.Code)
	}
}

// A chino-stream from before e36d558b, while the two roll out, takes no pass
// in a header: it refuses every request of a cast session, which the TV gets
// as 502 playback unavailable, with nothing of the pass and no end of its
// session, until the new one serves.
func TestACastSessionAgainstAnOldStreamServiceFailsClosed(t *testing.T) {
	cw := newCastWorld(t)
	old := newCastOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := streamVerify(streamKey(), r.URL.Query().Get("stream")); err != nil {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		typed("application/vnd.apple.mpegurl", playlistBody)(w, r)
	})
	h := cw.routerOn(t, cw.st, old.URL, cw.up.URL)
	session := castOf(t, h, bearerWith(t, cw.is, "sender-1", nil), castFilm)
	old.take()
	for _, path := range []string{"/api/v1/cast/items/" + castFilm + "/play/master.m3u8", "/api/v1/cast/items/" + castFilm + "/play/v0/seg-00001.m4s",
		"/api/v1/cast/play/subs/pgs-" + castFilm + ".vtt", "/api/v1/cast/play/fonts/font-" + castFilm + ".ttf"} {
		w := do(h, "GET", path, castHeader(session))
		pass := passOf(t, path, old.take())
		if w.Code != http.StatusBadGateway || holdsPass(w.Body.String(), pass) || w.Body.String() != errPlayback+"\n" {
			t.Errorf("%s against an old chino-stream: %d %q, want 502 %s", path, w.Code, w.Body, errPlayback)
		}
	}
	if w := do(h, "GET", "/api/v1/cast/session", castHeader(session)); w.Code != http.StatusOK {
		t.Errorf("the session: %d", w.Code)
	}
	if w := do(cw.router(t), "GET", "/api/v1/cast/items/"+castFilm+"/play/master.m3u8", castHeader(session)); w.Code != http.StatusOK {
		t.Errorf("the master once the new one serves: %d %q", w.Code, w.Body)
	}
}
