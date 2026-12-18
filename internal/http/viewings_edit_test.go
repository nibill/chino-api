package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func decode(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
}

// scanOne runs a query of one row on the test database into dest.
func scanOne(t *testing.T, dsn, query string, dest any) error {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	return c.QueryRow(ctx, query).Scan(dest)
}

// rowsOf are the viewings of month (YYYY-MM, UTC) as GET /me/viewings gives
// them: their viewing_id and the title id, newest first.
func rowsOf(t *testing.T, h http.Handler, user http.Header, month string) (ids []int64, items []string) {
	t.Helper()
	w := do(h, "GET", "/api/v1/me/viewings?month="+month+"&tz=UTC", user)
	if w.Code != http.StatusOK {
		t.Fatalf("GET viewings %s: %d %s", month, w.Code, w.Body)
	}
	var page struct {
		Items []struct {
			ID        string `json:"id"`
			ViewingID *int64 `json:"viewing_id"`
		} `json:"items"`
	}
	decode(t, w.Body.Bytes(), &page)
	for _, i := range page.Items {
		if i.ViewingID == nil {
			t.Fatalf("a row without viewing_id: %s", w.Body)
		}
		ids = append(ids, *i.ViewingID)
		items = append(items, i.ID)
	}
	return ids, items
}

func viewingPath(id int64) string { return "/api/v1/me/viewings/" + strconv.FormatInt(id, 10) }

// 16.C31: a viewing's day is changed by PATCH /me/viewings/{viewingId}?tz= with
// watched_on, one recorded by playback too; the mark follows the newest
// viewing, and stays where it is when a viewing that is not the newest moves.
func Test16C31AViewingsDayCanBeChanged(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	for _, day := range []string{"2026-03-01", "2026-05-01"} {
		if w := send(h, "POST", "/api/v1/me/items/m1/watched?tz=UTC", user, `{"watched_on":"`+day+`"}`); w.Code != 204 {
			t.Fatalf("mark %s: %d %s", day, w.Code, w.Body)
		}
	}
	may, _ := rowsOf(t, h, user, "2026-05")
	march, _ := rowsOf(t, h, user, "2026-03")
	if len(may) != 1 || len(march) != 1 {
		t.Fatalf("rows: may %v march %v", may, march)
	}

	// The older (not the newest) moves: the mark stays at May.
	if w := send(h, "PATCH", viewingPath(march[0])+"?tz=UTC", user, `{"watched_on":"2026-02-10"}`); w.Code != 204 {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body)
	}
	views, mark := viewingTimes(t, dsn, "v1", "m1")
	if len(views) != 2 || views[0] != "2026-02-10T12:00:00Z" || mark != "2026-05-01T12:00:00Z" {
		t.Fatalf("after moving the older: viewings %v, mark %q", views, mark)
	}
	// The newest moves back before the other: the mark takes the other's day.
	if w := send(h, "PATCH", viewingPath(may[0])+"?tz=Europe/Zurich", user, `{"watched_on":"2026-01-10"}`); w.Code != 204 {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body)
	}
	views, mark = viewingTimes(t, dsn, "v1", "m1")
	if len(views) != 2 || views[0] != "2026-01-10T11:00:00Z" || mark != "2026-02-10T12:00:00Z" {
		t.Fatalf("after moving the newest: viewings %v, mark %q", views, mark)
	}
	if ids, _ := rowsOf(t, h, user, "2026-01"); len(ids) != 1 || ids[0] != may[0] {
		t.Errorf("the moved viewing keeps its id: %v, want %d", ids, may[0])
	}

	// A viewing recorded by playback (a mark without a day, now's) moves too.
	if w := send(h, "POST", "/api/v1/me/items/m2/watched", user, ``); w.Code != 204 {
		t.Fatalf("mark m2: %d %s", w.Code, w.Body)
	}
	var played int64
	if err := scanOne(t, dsn, `SELECT id FROM viewings WHERE user_id = 'v1' AND item_id = 'm2'`, &played); err != nil {
		t.Fatal(err)
	}
	if w := send(h, "PATCH", viewingPath(played)+"?tz=UTC", user, `{"watched_on":"2026-04-04"}`); w.Code != 204 {
		t.Fatalf("PATCH of a played viewing: %d %s", w.Code, w.Body)
	}
	if views, mark = viewingTimes(t, dsn, "v1", "m2"); len(views) != 1 || views[0] != "2026-04-04T12:00:00Z" || mark != views[0] {
		t.Errorf("played viewing moved: %v, mark %q", views, mark)
	}
}

// 16.C31: a day later than today, a value that is no day, a body without
// the day and a missing zone are refused with the codes of 16.C30, and the
// viewing stays.
func Test16C31AViewingCannotBeMovedLater(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	if w := send(h, "POST", "/api/v1/me/items/m1/watched?tz=UTC", user, `{"watched_on":"2026-03-01"}`); w.Code != 204 {
		t.Fatalf("mark: %d", w.Code)
	}
	ids, _ := rowsOf(t, h, user, "2026-03")
	future := `{"error":"watched_on_in_future","detail":"watched_on is today or earlier in the viewer's time zone"}` + "\n"
	form := `{"error":"watched_on_invalid","detail":"watched_on is a day, YYYY-MM-DD"}` + "\n"
	for _, tc := range []struct {
		body, query string
		code        int
		want        string
	}{
		{`{"watched_on":"2999-01-01"}`, "tz=UTC", 400, future},
		{`{"watched_on":"2026-02-30"}`, "tz=UTC", 400, form},
		{`{"watched_on":"yesterday"}`, "tz=UTC", 400, form},
		{`{}`, "tz=UTC", 400, form},
		{`{"watched_on":"2026-03-02"}`, "", 400, ""},
		{`{"watched_on":"2026-03-02"}`, "tz=Nowhere/Land", 400, ""},
		{`nope`, "tz=UTC", 400, ""},
	} {
		w := send(h, "PATCH", viewingPath(ids[0])+"?"+tc.query, user, tc.body)
		if w.Code != tc.code || (tc.want != "" && w.Body.String() != tc.want) {
			t.Errorf("%s ?%s: %d %q, want %d %q", tc.body, tc.query, w.Code, w.Body, tc.code, tc.want)
		}
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 1 || views[0] != "2026-03-01T12:00:00Z" || mark != views[0] {
		t.Errorf("refused changes moved the viewing: %v, mark %q", views, mark)
	}
}

// 16.C31: deleting the newest of two viewings moves the mark to the older;
// deleting the only viewing takes the mark off, so the title is gone from
// /me/watched and the months' counts, while another title's viewing stays.
func Test16C31DeletingAViewingFollowsToTheMarkAndTheCounts(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	for _, m := range [][2]string{{"m1", "2026-03-01"}, {"m1", "2026-05-01"}, {"m2", "2026-05-02"}} {
		if w := send(h, "POST", "/api/v1/me/items/"+m[0]+"/watched?tz=UTC", user, `{"watched_on":"`+m[1]+`"}`); w.Code != 204 {
			t.Fatalf("mark %v: %d", m, w.Code)
		}
	}
	may, items := rowsOf(t, h, user, "2026-05")
	if len(may) != 2 || items[0] != "m2" || items[1] != "m1" {
		t.Fatalf("May rows %v %v", may, items)
	}
	if w := send(h, "DELETE", viewingPath(may[1]), user, ""); w.Code != 204 {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 1 || mark != "2026-03-01T12:00:00Z" {
		t.Errorf("after deleting the newest: viewings %v, mark %q", views, mark)
	}
	march, _ := rowsOf(t, h, user, "2026-03")
	if w := send(h, "DELETE", viewingPath(march[0]), user, ""); w.Code != 204 {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 0 || mark != "" {
		t.Errorf("after deleting the last: viewings %v, mark %q", views, mark)
	}
	w := do(h, "GET", "/api/v1/me/watched", user)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"m1"`) || !strings.Contains(w.Body.String(), `"m2"`) {
		t.Errorf("GET /me/watched: %d %s", w.Code, w.Body)
	}
	w = do(h, "GET", "/api/v1/me/viewings/months?tz=UTC", user)
	if got := monthsOf(t, w.Body.Bytes()); got != "2026-05:1" {
		t.Errorf("months %q, want 2026-05:1", got)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m2"); len(views) != 1 || mark != "2026-05-02T12:00:00Z" {
		t.Errorf("another title was touched: %v, mark %q", views, mark)
	}
}

// 16.C31: another account's viewing, an id nobody has and one that is no
// number are 404 for both routes, and the other account's viewing stays.
func Test16C31AnotherAccountsOrUnknownViewingIs404(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	anna := bearerWith(t, is, "v1", nil)
	bob := bearerWith(t, is, "v2", nil)
	if w := send(h, "POST", "/api/v1/me/items/m1/watched?tz=UTC", anna, `{"watched_on":"2026-03-01"}`); w.Code != 204 {
		t.Fatalf("mark: %d", w.Code)
	}
	ids, _ := rowsOf(t, h, anna, "2026-03")
	for _, path := range []string{viewingPath(ids[0]), viewingPath(ids[0] + 1000), "/api/v1/me/viewings/abc"} {
		if w := send(h, "DELETE", path, bob, ""); w.Code != 404 {
			t.Errorf("DELETE %s as another: %d, want 404", path, w.Code)
		}
		if w := send(h, "PATCH", path+"?tz=UTC", bob, `{"watched_on":"2026-03-02"}`); w.Code != 404 {
			t.Errorf("PATCH %s as another: %d, want 404", path, w.Code)
		}
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 1 || views[0] != "2026-03-01T12:00:00Z" || mark != views[0] {
		t.Errorf("anna's viewing changed: %v, mark %q", views, mark)
	}
}

// 16.C31: of a file that plays several episodes, only the viewing named
// moves or goes; the other episode's viewing and mark stay.
func Test16C31OnlyTheNamedEpisodeOfAFileChanges(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	kat := newFileCatalog(t, map[string][]string{"show": {"S05E14", "S05E15-E16"}})
	h := filesRouter(t, is, kat.URL, st)
	user := bearerWith(t, is, "v1", nil)
	if w := send(h, "POST", "/api/v1/me/items/s05e16/watched?tz=UTC", user, `{"watched_on":"2026-03-01"}`); w.Code != 204 {
		t.Fatalf("mark: %d %s", w.Code, w.Body)
	}
	var holder, covered int64
	if err := scanOne(t, dsn, `SELECT id FROM viewings WHERE user_id = 'v1' AND item_id = 's05e15'`, &holder); err != nil {
		t.Fatal(err)
	}
	if err := scanOne(t, dsn, `SELECT id FROM viewings WHERE user_id = 'v1' AND item_id = 's05e16'`, &covered); err != nil {
		t.Fatal(err)
	}
	if w := send(h, "PATCH", viewingPath(holder)+"?tz=UTC", user, `{"watched_on":"2026-02-01"}`); w.Code != 204 {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body)
	}
	v15, m15 := viewingTimes(t, dsn, "v1", "s05e15")
	v16, m16 := viewingTimes(t, dsn, "v1", "s05e16")
	if len(v15) != 1 || v15[0] != "2026-02-01T12:00:00Z" || m15 != v15[0] ||
		len(v16) != 1 || v16[0] != "2026-03-01T12:00:00Z" || m16 != v16[0] {
		t.Fatalf("after moving one: s05e15 %v %q, s05e16 %v %q", v15, m15, v16, m16)
	}
	if w := send(h, "DELETE", viewingPath(covered), user, ""); w.Code != 204 {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	v15, m15 = viewingTimes(t, dsn, "v1", "s05e15")
	v16, m16 = viewingTimes(t, dsn, "v1", "s05e16")
	if len(v15) != 1 || m15 != "2026-02-01T12:00:00Z" || len(v16) != 0 || m16 != "" {
		t.Errorf("after deleting the other: s05e15 %v %q, s05e16 %v %q", v15, m15, v16, m16)
	}
}

// 16.C31: a title taken off the watched list keeps its viewings (they are in
// the history); moving one makes no mark, and deleting one leaves none.
func Test16C31ChangingAViewingOfAnUnmarkedTitleMakesNoMark(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	for _, day := range []string{"2026-03-01", "2026-05-01"} {
		if w := send(h, "POST", "/api/v1/me/items/m1/watched?tz=UTC", user, `{"watched_on":"`+day+`"}`); w.Code != 204 {
			t.Fatalf("mark: %d", w.Code)
		}
	}
	if w := send(h, "DELETE", "/api/v1/me/items/m1/watched", user, ""); w.Code != 204 {
		t.Fatalf("unmark: %d", w.Code)
	}
	may, _ := rowsOf(t, h, user, "2026-05")
	march, _ := rowsOf(t, h, user, "2026-03")
	if len(may) != 1 || len(march) != 1 {
		t.Fatalf("rows %v %v: unmarking must keep the viewings", may, march)
	}
	if w := send(h, "PATCH", viewingPath(may[0])+"?tz=UTC", user, `{"watched_on":"2026-06-01"}`); w.Code != 204 {
		t.Fatalf("PATCH: %d %s", w.Code, w.Body)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 2 || views[1] != "2026-06-01T12:00:00Z" || mark != "" {
		t.Errorf("after moving: viewings %v, mark %q", views, mark)
	}
	if w := send(h, "DELETE", viewingPath(march[0]), user, ""); w.Code != 204 {
		t.Fatalf("DELETE: %d", w.Code)
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 1 || mark != "" {
		t.Errorf("after deleting: viewings %v, mark %q", views, mark)
	}
}
