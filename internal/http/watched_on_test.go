package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// viewingTimes are the times (UTC, RFC 3339) of user's viewings of item,
// oldest first, and the time of its mark ("" without one).
func viewingTimes(t *testing.T, dsn, user, item string) ([]string, string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, `SELECT to_char(watched_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM viewings WHERE user_id = $1 AND item_id = $2 ORDER BY watched_at, id`, user, item)
	if err != nil {
		t.Fatal(err)
	}
	var views []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		views = append(views, s)
	}
	rows.Close()
	mark := ""
	err = c.QueryRow(ctx, `SELECT to_char(watched_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM watched_history WHERE user_id = $1 AND item_id = $2`, user, item).Scan(&mark)
	if err != nil && err != pgx.ErrNoRows {
		t.Fatal(err)
	}
	return views, mark
}

// 16.C30: a manual mark takes the day it was watched. The viewing is at noon
// of that day in the viewer's zone (10:00Z in June at +02:00, 11:00Z in
// January at +01:00); a title marked again adds a viewing; the mark is the
// latest viewing, so a day before it does not move it back; a mark of today
// is at noon where that has passed and now where it is still to come. No
// fixed time is waited for: the days are far in the past, or today and
// tomorrow of the zone.
func Test16C30AManualMarkTakesTheDayItWasWatched(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	zone := url.QueryEscape("Europe/Zurich")
	mark := func(body, query string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/me/items/m1/watched?"+query, strings.NewReader(body))
		r.Header = user.Clone()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	ok := func(body, query string) {
		t.Helper()
		if w := mark(body, query); w.Code != http.StatusNoContent {
			t.Fatalf("POST watched %s ?%s: %d %s", body, query, w.Code, w.Body)
		}
	}

	ok(`{"watched_on":"2026-06-15"}`, "tz="+zone)
	views, at := viewingTimes(t, dsn, "v1", "m1")
	if len(views) != 1 || views[0] != "2026-06-15T10:00:00Z" || at != "2026-06-15T10:00:00Z" {
		t.Fatalf("June day: viewings %v, mark %q", views, at)
	}
	// Another day of the same title: a second viewing, the mark the later.
	ok(`{"watched_on":"2026-01-10"}`, "tz="+zone)
	views, at = viewingTimes(t, dsn, "v1", "m1")
	if len(views) != 2 || views[0] != "2026-01-10T11:00:00Z" || views[1] != "2026-06-15T10:00:00Z" || at != "2026-06-15T10:00:00Z" {
		t.Fatalf("an earlier day after a later one: viewings %v, mark %q", views, at)
	}
	// The same day again is a rewatch, too.
	ok(`{"watched_on":"2026-06-15"}`, "tz="+zone)
	if views, _ = viewingTimes(t, dsn, "v1", "m1"); len(views) != 3 {
		t.Errorf("the same day twice: viewings %v, want 3", views)
	}
	// A mark made now is the newest; a day before it leaves the mark alone.
	ok("", "")
	_, now := viewingTimes(t, dsn, "v1", "m1")
	ok(`{"watched_on":"2026-02-01"}`, "tz="+zone)
	views, at = viewingTimes(t, dsn, "v1", "m1")
	if len(views) != 5 || at != now || at <= "2026-06-15T10:00:00Z" {
		t.Errorf("a past day after a mark of now: viewings %v, mark %q, want %q", views, at, now)
	}

	// Today of the zone is accepted. Its viewing is at the zone's noon where
	// that has passed, and now where it is still to come (never later than
	// now). Each title is marked once, so its only viewing is the one
	// asked about. Etc/GMT-12 is twelve hours ahead of UTC: whatever the
	// hour, noon has passed in one of it and UTC and not in the other, so
	// both branches run; Kiritimati and Pago Pago are on the far sides of the
	// date line, where today is not UTC's.
	for i, name := range []string{"UTC", "Etc/GMT-12", "Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		item := fmt.Sprintf("m%d", 10+i)
		before := dbNow(t, dsn)
		today := before.In(loc)
		noon := time.Date(today.Year(), today.Month(), today.Day(), 12, 0, 0, 0, loc)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/me/items/"+item+"/watched?tz="+url.QueryEscape(name),
			strings.NewReader(`{"watched_on":"`+today.Format("2006-01-02")+`"}`))
		r.Header = user.Clone()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("today in %s: %d %s", name, w.Code, w.Body)
		}
		after := dbNow(t, dsn)
		views, at := viewingTimes(t, dsn, "v1", item)
		if len(views) != 1 || at != views[0] {
			t.Fatalf("today in %s: viewings %v, mark %q", name, views, at)
		}
		got, err := time.Parse(time.RFC3339, views[0])
		if err != nil {
			t.Fatal(err)
		}
		passed := func(now time.Time) bool { return !now.Before(noon) }
		inNow := !got.Before(before.Truncate(time.Second)) && !got.After(after)
		switch {
		case passed(before) && passed(after):
			if !got.Equal(noon) {
				t.Errorf("today in %s, noon passed: viewing %v, want %v", name, got, noon.UTC())
			}
		case !passed(before) && !passed(after):
			if !inNow {
				t.Errorf("today in %s, noon to come: viewing %v, want now (%v to %v)", name, got, before, after)
			}
		default: // noon came during the request: either is right
			if !got.Equal(noon) && !inNow {
				t.Errorf("today in %s, noon came during the request: viewing %v", name, got)
			}
		}
	}
}

// dbNow is the database's clock, which the viewings are written with.
func dbNow(t *testing.T, dsn string) time.Time {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var now time.Time
	if err := c.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// 16.C30: a later day than today in the viewer's zone is refused with a code
// (400, ADR-0023 part 4), and so is a value that is no day, a day with
// played_ms_ago, and a day without a zone; nothing is written.
func Test16C30ALaterDayAndAMalformedOneAreRefused(t *testing.T) {
	st, dsn := testStoreAt(t)
	is := newIssuer(t)
	h := filesRouter(t, is, viewingsCatalog(t, nil).URL, st)
	user := bearerWith(t, is, "v1", nil)
	post := func(body, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/me/items/m1/watched?"+query, strings.NewReader(body))
		r.Header = user.Clone()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// Tomorrow in the zone, which is today in UTC for part of the day: the
	// zone's day decides.
	zone := "Pacific/Kiritimati"
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	tomorrow := time.Now().In(loc).AddDate(0, 0, 1).Format("2006-01-02")
	future := `{"error":"watched_on_in_future","detail":"watched_on is today or earlier in the viewer's time zone"}` + "\n"
	form := `{"error":"watched_on_invalid","detail":"watched_on is a day, YYYY-MM-DD"}` + "\n"
	both := `{"error":"watched_on_invalid","detail":"watched_on and played_ms_ago are not sent together"}` + "\n"
	for _, tc := range []struct{ body, query, want string }{
		{`{"watched_on":"` + tomorrow + `"}`, "tz=" + url.QueryEscape(zone), future},
		{`{"watched_on":"2999-01-01"}`, "tz=UTC", future},
		{`{"watched_on":"2026-13-01"}`, "tz=UTC", form},
		{`{"watched_on":"2026-02-30"}`, "tz=UTC", form},
		{`{"watched_on":"15.06.2026"}`, "tz=UTC", form},
		{`{"watched_on":""}`, "tz=UTC", form},
		{`{"watched_on":"2026-06-15","played_ms_ago":1000}`, "tz=UTC", both},
	} {
		w := post(tc.body, tc.query)
		if w.Code != http.StatusBadRequest || w.Body.String() != tc.want {
			t.Errorf("%s ?%s: %d %q, want 400 %q", tc.body, tc.query, w.Code, w.Body, tc.want)
		}
	}
	for _, query := range []string{"", "tz=Nowhere/Land", "tz=Local"} {
		if w := post(`{"watched_on":"2026-06-15"}`, query); w.Code != http.StatusBadRequest {
			t.Errorf("a day with ?%s: %d, want 400", query, w.Code)
		}
	}
	if views, mark := viewingTimes(t, dsn, "v1", "m1"); len(views) != 0 || mark != "" {
		t.Errorf("refused marks wrote viewings %v, mark %q", views, mark)
	}
	// Without the field, a mark is now's with no zone asked.
	if w := post("", ""); w.Code != http.StatusNoContent {
		t.Errorf("a mark without a body: %d", w.Code)
	}
}
