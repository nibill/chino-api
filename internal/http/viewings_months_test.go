package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
)

// viewingsCatalog is a katalog-api of movies (ids that begin with m) and
// episodes (e). An id that begins with f is one it fails for (500) while
// failing is set; any other id is no title (404).
func viewingsCatalog(t *testing.T, failing *atomic.Bool) *recorder {
	return newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/api/v1/items/")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case failing != nil && failing.Load():
			http.Error(w, "down", http.StatusInternalServerError)
		case !ok || strings.Contains(id, "/") || id == "":
			http.NotFound(w, r)
		case id[0] == 'm':
			_, _ = io.WriteString(w, `{"id":"`+id+`","type":"movie","title":"Title `+id+`"}`)
		case id[0] == 'e':
			_, _ = io.WriteString(w, `{"id":"`+id+`","type":"episode","title":"Title `+id+`","season_number":1,"episode_number":1}`)
		case id[0] == 'f':
			http.Error(w, "broken", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
}

// viewAt writes viewings of user's at exact times (UTC), as {item, time}.
func viewAt(t *testing.T, dsn, user string, rows [][2]string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for _, row := range rows {
		if _, err := c.Exec(ctx, `INSERT INTO viewings (user_id, item_id, watched_at) VALUES ($1, $2, $3::timestamptz AT TIME ZONE 'UTC')`,
			user, row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
}

// monthsOf is a GET /me/viewings/months answer as "2026-11:2 2026-10:1".
func monthsOf(t *testing.T, body []byte) string {
	t.Helper()
	var v struct {
		Months *[]struct {
			Month string `json:"month"`
			Count int    `json:"count"`
		} `json:"months"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Months == nil {
		t.Fatalf("%s: %v", body, err)
	}
	var out []string
	for _, m := range *v.Months {
		out = append(out, fmt.Sprintf("%s:%d", m.Month, m.Count))
	}
	return strings.Join(out, " ")
}

type viewingsPage struct {
	Count int `json:"count"`
	Items []struct {
		ID        string `json:"id"`
		WatchedAt string `json:"watched_at"`
	} `json:"items"`
}

func viewingsPageOf(t *testing.T, body []byte) viewingsPage {
	t.Helper()
	var v viewingsPage
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return v
}

func (p viewingsPage) ids() string {
	var out []string
	for _, i := range p.Items {
		out = append(out, i.ID)
	}
	return strings.Join(out, " ")
}

func tz(zone string) string { return "tz=" + url.QueryEscape(zone) }

// 16.C29: the months with a count, and a month's viewings. Against Postgres
// (CHINO_API_TEST_DATABASE_URL). The month boundary is the zone's (23:30Z on
// 31 Oct is November at +01:00), every viewing counts (the same movie twice
// in a month is two), a title the account cannot see is neither counted nor
// listed, and kind filters movies and shows.
func Test16C29MonthsAreCountedInTheViewersZone(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"m1", "2026-11-11T10:00:00Z"},
		{"m1", "2026-11-12T10:00:00Z"}, // the same movie again
		{"m1", "2026-12-03T10:00:00Z"},
		{"e1", "2026-10-31T23:30:00Z"}, // November at +01:00
		{"gone", "2026-11-13T10:00:00Z"},
		{"m2", "2026-03-29T00:30:00Z"}, // 01:30 at +01:00, before the clocks go forward
		{"m3", "2026-03-31T22:30:00Z"}, // 1 April at +02:00 (DST), still 31 March in UTC
	})
	viewAt(t, dsn, "v2", [][2]string{{"m1", "2026-11-02T10:00:00Z"}})
	user := bearerWith(t, is, "v1", nil)

	for _, tc := range []struct{ query, want string }{
		{"?kind=all&tz=UTC", "2026-12:1 2026-11:2 2026-10:1 2026-03:2"},
		{"?kind=all&" + tz("Europe/Zurich"), "2026-12:1 2026-11:3 2026-04:1 2026-03:1"},
		{"?kind=movies&" + tz("Europe/Zurich"), "2026-12:1 2026-11:2 2026-04:1 2026-03:1"},
		{"?kind=shows&" + tz("Europe/Zurich"), "2026-11:1"},
		{"?kind=shows&tz=UTC", "2026-10:1"},
		{"?" + tz("Europe/Zurich"), "2026-12:1 2026-11:3 2026-04:1 2026-03:1"}, // kind left out is all
		{"?kind=all&" + tz("Pacific/Kiritimati"), "2026-12:1 2026-11:3 2026-04:1 2026-03:1"},
	} {
		w := do(h, http.MethodGet, "/api/v1/me/viewings/months"+tc.query, user)
		if w.Code != http.StatusOK {
			t.Errorf("months%s: %d %s", tc.query, w.Code, w.Body)
			continue
		}
		if got := monthsOf(t, w.Body.Bytes()); got != tc.want {
			t.Errorf("months%s: %q, want %q", tc.query, got, tc.want)
		}
	}

	// An empty history is [], not null.
	w := do(h, http.MethodGet, "/api/v1/me/viewings/months?kind=all&tz=UTC", bearerWith(t, is, "nobody", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"months":[]}` {
		t.Errorf("empty history: %d %s", w.Code, w.Body)
	}
}

// 16.C29: the example of the row: viewings on 11 Nov, 12 Nov and 3 Dec are
// two entries in November and one in December; the movie watched twice in
// November is listed twice, each with its own day in the zone.
func Test16C29ANovemberHoldsEachViewingOfAMovie(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"m1", "2026-11-11T10:00:00Z"},
		{"m1", "2026-11-12T23:30:00Z"},
		{"m1", "2026-12-03T10:00:00Z"},
		{"e1", "2026-10-31T23:30:00Z"},
	})
	user := bearerWith(t, is, "v1", nil)

	w := do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-11&kind=all&tz=UTC", user)
	p := viewingsPageOf(t, w.Body.Bytes())
	if w.Code != 200 || p.Count != 2 || p.ids() != "m1 m1" || p.Items[0].WatchedAt != "2026-11-12T23:30:00Z" || p.Items[1].WatchedAt != "2026-11-11T10:00:00Z" {
		t.Errorf("November in UTC: %d %s", w.Code, w.Body)
	}
	w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-11&kind=all&"+tz("Europe/Zurich"), user)
	p = viewingsPageOf(t, w.Body.Bytes())
	if w.Code != 200 || p.Count != 3 || p.ids() != "m1 m1 e1" ||
		p.Items[0].WatchedAt != "2026-11-13T00:30:00+01:00" || p.Items[2].WatchedAt != "2026-11-01T00:30:00+01:00" {
		t.Errorf("November at +01:00: %d %s", w.Code, w.Body)
	}
	w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-12&kind=movies&tz=UTC", user)
	if p = viewingsPageOf(t, w.Body.Bytes()); w.Code != 200 || p.Count != 1 || p.ids() != "m1" {
		t.Errorf("December: %d %s", w.Code, w.Body)
	}
	w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-11&kind=shows&"+tz("Europe/Zurich"), user)
	if p = viewingsPageOf(t, w.Body.Bytes()); w.Code != 200 || p.Count != 1 || p.ids() != "e1" {
		t.Errorf("November shows: %d %s", w.Code, w.Body)
	}
	// A month of none: count 0 and items [].
	w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2025-01&kind=all&tz=UTC", user)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"items":[]`) || viewingsPageOf(t, w.Body.Bytes()).Count != 0 {
		t.Errorf("a month of none: %d %s", w.Code, w.Body)
	}
}

// 16.C29: 75 entries in one month come in pages, the count says 75, and the
// pages give exactly the 75 rows, in order, without a repeat or a gap. An
// unavailable title is neither listed nor counted, so count == rows.
func Test16C29AMonthOf75LoadsInPagesAndTheCountIsTheRows(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	var rows [][2]string
	for i := range 75 {
		rows = append(rows, [2]string{fmt.Sprintf("m%d", i), fmt.Sprintf("2026-03-%02dT12:%02d:00Z", 1+i%28, i%60)})
	}
	rows = append(rows, [2]string{"gone", "2026-03-10T09:00:00Z"}, [2]string{"gone2", "2026-03-11T09:00:00Z"})
	viewAt(t, dsn, "v1", rows)
	user := bearerWith(t, is, "v1", nil)

	w := do(h, http.MethodGet, "/api/v1/me/viewings/months?kind=all&tz=UTC", user)
	if got := monthsOf(t, w.Body.Bytes()); got != "2026-03:75" {
		t.Fatalf("months: %q", got)
	}
	seen := map[string]bool{}
	var order []string
	for offset := 0; ; offset += 30 {
		w := do(h, http.MethodGet, fmt.Sprintf("/api/v1/me/viewings?month=2026-03&kind=all&tz=UTC&limit=30&offset=%d", offset), user)
		p := viewingsPageOf(t, w.Body.Bytes())
		if w.Code != 200 || p.Count != 75 {
			t.Fatalf("page at %d: %d %s", offset, w.Code, w.Body)
		}
		if len(p.Items) == 0 {
			break
		}
		if len(p.Items) > 30 {
			t.Fatalf("page at %d has %d rows", offset, len(p.Items))
		}
		for _, i := range p.Items {
			order = append(order, i.WatchedAt)
			seen[i.ID] = true
		}
	}
	if len(order) != 75 || len(seen) != 75 || seen["gone"] || seen["gone2"] {
		t.Errorf("pages gave %d rows, %d distinct titles", len(order), len(seen))
	}
	for i := 1; i < len(order); i++ {
		if order[i-1] < order[i] {
			t.Errorf("not newest first at %d: %s then %s", i, order[i-1], order[i])
			break
		}
	}
	// The limit is as /me/watched's: another value is the default (60).
	w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-03&kind=all&tz=UTC&limit=500", user)
	if p := viewingsPageOf(t, w.Body.Bytes()); len(p.Items) != 60 {
		t.Errorf("limit=500 gave %d rows, want 60", len(p.Items))
	}
}

// 16.C29: a count equals the rows listed for every kind, also when the
// history is longer than one call of katalog's kinds asks.
func Test16C29TheCountEqualsTheRowsForEachKind(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	var rows [][2]string
	for i := range 620 {
		id := fmt.Sprintf("m%d", i)
		if i%3 == 0 {
			id = fmt.Sprintf("e%d", i)
		}
		if i%7 == 0 {
			id = fmt.Sprintf("x%d", i) // no title
		}
		rows = append(rows, [2]string{id, fmt.Sprintf("2026-%02d-%02dT10:00:00Z", 1+i%2, 1+i%28)})
	}
	viewAt(t, dsn, "v1", rows)
	user := bearerWith(t, is, "v1", nil)
	for _, kind := range []string{"all", "movies", "shows"} {
		w := do(h, http.MethodGet, "/api/v1/me/viewings/months?tz=UTC&kind="+kind, user)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", kind, w.Code, w.Body)
		}
		var v struct {
			Months []struct {
				Month string `json:"month"`
				Count int    `json:"count"`
			} `json:"months"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || len(v.Months) != 2 {
			t.Fatalf("%s: %s", kind, w.Body)
		}
		for _, m := range v.Months {
			listed := 0
			for offset := 0; ; offset += 200 {
				w := do(h, http.MethodGet, fmt.Sprintf("/api/v1/me/viewings?month=%s&tz=UTC&kind=%s&limit=200&offset=%d", m.Month, kind, offset), user)
				p := viewingsPageOf(t, w.Body.Bytes())
				if w.Code != 200 || p.Count != m.Count {
					t.Fatalf("%s %s: %d %s, count want %d", kind, m.Month, w.Code, w.Body, m.Count)
				}
				if len(p.Items) == 0 {
					break
				}
				listed += len(p.Items)
			}
			if listed != m.Count {
				t.Errorf("%s %s: counted %d, listed %d", kind, m.Month, m.Count, listed)
			}
		}
	}
}

// 16.C29: a capped viewer is counted and listed only what its cap allows,
// and the same for both answers.
func Test16C29ATitleTheCapHidesIsNeitherListedNorCounted(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, ratedKatalog(t).URL, st)
	viewAt(t, dsn, "kid-3", [][2]string{
		{"kid", "2026-11-02T10:00:00Z"},
		{"adult", "2026-11-03T10:00:00Z"},
		{"ep6", "2026-11-04T10:00:00Z"},
	})
	viewAt(t, dsn, "adult-3", [][2]string{
		{"kid", "2026-11-02T10:00:00Z"},
		{"adult", "2026-11-03T10:00:00Z"},
	})
	for _, tc := range []struct {
		user  string
		claim any
		want  int
	}{{"adult-3", nil, 2}, {"kid-3", 12, 2}} {
		user := bearerWith(t, is, tc.user, tc.claim)
		w := do(h, http.MethodGet, "/api/v1/me/viewings/months?kind=all&tz=UTC", user)
		if got := monthsOf(t, w.Body.Bytes()); got != fmt.Sprintf("2026-11:%d", tc.want) {
			t.Errorf("%s months: %q", tc.user, got)
		}
		w = do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-11&kind=all&tz=UTC", user)
		if p := viewingsPageOf(t, w.Body.Bytes()); p.Count != tc.want || len(p.Items) != tc.want {
			t.Errorf("%s list: count %d, %d rows: %s", tc.user, p.Count, len(p.Items), w.Body)
		}
	}
}

// 16.C29: bad parameters are 400 of plain text; a viewer without a bearer
// is 401.
func Test16C29BadParametersAre400(t *testing.T) {
	st, _ := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	for _, q := range []string{
		"/months",                              // tz missing
		"/months?kind=all",                     // tz missing
		"/months?kind=all&tz=",                 // tz empty
		"/months?kind=all&tz=Mars/Base",        // not a zone
		"/months?kind=all&tz=Local",            // not an IANA zone
		"/months?kind=films&tz=UTC",            // kind
		"/months?kind=all&kind=movies&tz=UTC",  // kind twice
		"/months?kind=all&tz=UTC&tz=UTC",       // tz twice
		"?kind=all&tz=UTC",                     // month missing
		"?month=2026-13&kind=all&tz=UTC",       // not a month
		"?month=2026-1&kind=all&tz=UTC",        // not YYYY-MM
		"?month=2026-11-01&kind=all&tz=UTC",    // a day
		"?month=2026-11&kind=films&tz=UTC",     // kind
		"?month=2026-11&kind=all",              // tz missing
		"?month=2026-11&kind=all&tz=Mars/Base", // not a zone
		"?month=2026-11&month=2026-10&tz=UTC",  // month twice
	} {
		w := do(h, http.MethodGet, "/api/v1/me/viewings"+q, user)
		ct := w.Header().Get("Content-Type")
		if w.Code != http.StatusBadRequest || !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("%s: %d %q %s", q, w.Code, ct, w.Body)
		}
	}
	if w := do(h, http.MethodGet, "/api/v1/me/viewings/months?tz=UTC", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no bearer: %d", w.Code)
	}
}

// 16.C29: where katalog-api fails, for some of the titles or all, both
// answers are 502 and give no count of the others.
func Test16C29AKatalogFailureIs502NotAPartialCount(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	var down atomic.Bool
	h := filesRouter(t, is, viewingsCatalog(t, &down).URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"m1", "2026-11-11T10:00:00Z"},
		{"m2", "2026-11-12T10:00:00Z"},
		{"f1", "2026-11-13T10:00:00Z"},
	})
	user := bearerWith(t, is, "v1", nil)
	for _, path := range []string{
		"/api/v1/me/viewings/months?kind=all&tz=UTC",
		"/api/v1/me/viewings?month=2026-11&kind=all&tz=UTC",
		"/api/v1/me/viewings/months?kind=movies&tz=UTC",
	} {
		if w := do(h, http.MethodGet, path, user); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "count") {
			t.Errorf("one title failing, %s: %d %s", path, w.Code, w.Body)
		}
	}
	down.Store(true)
	for _, path := range []string{
		"/api/v1/me/viewings/months?kind=all&tz=UTC",
		"/api/v1/me/viewings?month=2026-11&kind=shows&tz=UTC",
	} {
		if w := do(h, http.MethodGet, path, user); w.Code != http.StatusBadGateway {
			t.Errorf("katalog down, %s: %d %s", path, w.Code, w.Body)
		}
	}
}

// 16.C29: the list of one month asks katalog-api for the titles of that
// month only, not for those of the whole history (and the month's edges are
// the zone's).
func Test16C29AMonthsListAsksKatalogOnlyForItsTitles(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat := viewingsCatalog(t, nil)
	h := filesRouter(t, is, kat.URL, st)
	viewAt(t, dsn, "v1", [][2]string{
		{"m-oct", "2026-10-10T10:00:00Z"},
		{"m-edge-in", "2026-10-31T23:30:00Z"}, // November at +01:00
		{"m-nov", "2026-11-10T10:00:00Z"},
		{"m-edge-out", "2026-11-30T23:30:00Z"}, // December at +01:00
		{"m-dec", "2026-12-10T10:00:00Z"},
	})
	user := bearerWith(t, is, "v1", nil)
	kat.take()
	w := do(h, http.MethodGet, "/api/v1/me/viewings?month=2026-11&kind=all&"+tz("Europe/Zurich"), user)
	p := viewingsPageOf(t, w.Body.Bytes())
	if w.Code != 200 || p.Count != 2 || p.ids() != "m-nov m-edge-in" {
		t.Fatalf("November: %d %s", w.Code, w.Body)
	}
	asked := strings.Join(kat.take(), " ")
	for _, id := range []string{"m-oct", "m-edge-out", "m-dec"} {
		if strings.Contains(asked, "/"+id+" ") || strings.HasSuffix(asked, "/"+id) {
			t.Errorf("katalog was asked for %s, not of November: %s", id, asked)
		}
	}
}
