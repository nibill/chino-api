package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A title saved in its finished end - its last 5 % or 2 minutes, whichever
// is longer (store.Finished) - counts as watched and has no resume point,
// whichever client saved it; an episode's next takes over in Continue
// Watching, with that one's own resume point where it has one.
func TestAFinishedTitleIsWatchedAndHasNoResumePoint(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	// Episodes of 22 min: their last 2 min finish them.
	kat := newFileCatalog(t, map[string][]string{"show": {"S01E01", "S01E02", "S01E03"}})
	h := filesRouter(t, is, kat.URL, st)
	ctx := context.Background()

	post := func(t *testing.T, header http.Header, id string, pos, dur int, extra ...string) {
		t.Helper()
		body := fmt.Sprintf(`{"position_sec":%d,"duration_sec":%d%s}`, pos, dur, strings.Join(extra, ""))
		if w := send(h, "POST", "/api/v1/items/"+id+"/progress", header, body); w.Code != http.StatusNoContent {
			t.Fatalf("%s's progress: %d %s", id, w.Code, w.Body)
		}
	}
	resume := func(t *testing.T, header http.Header, id string) string {
		t.Helper()
		w := do(h, "GET", "/api/v1/items/"+id+"/progress", header)
		if w.Code != http.StatusOK {
			t.Fatalf("%s's progress: %d %s", id, w.Code, w.Body)
		}
		return strings.TrimSpace(w.Body.String())
	}
	watched := func(t *testing.T, sub string, ids ...string) string {
		t.Helper()
		got, err := st.WatchedAtBatch(ctx, sub, ids)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, id := range ids {
			if _, ok := got[id]; ok {
				out = append(out, id)
			}
		}
		return strings.Join(out, " ")
	}
	cards := func(t *testing.T, header http.Header) string {
		t.Helper()
		var out []string
		for _, c := range continueCards(t, h, header) {
			s := fmt.Sprintf("%s@%d", c.ID, c.PositionSec)
			if c.UpNext {
				s += " up next"
			}
			out = append(out, s)
		}
		return strings.Join(out, ", ")
	}

	// A film of 2 h: in its last 5 % (6 min) it is finished, before them not.
	film := bearerWith(t, is, "film-viewer", nil)
	post(t, film, "film", 3600, 7200)
	if got := resume(t, film, "film"); got != `{"position_sec":3600}` {
		t.Errorf("a film in its middle: %s, want its position", got)
	}
	if got := watched(t, "film-viewer", "film"); got != "" {
		t.Errorf("a film in its middle is marked watched")
	}
	post(t, film, "film", 6840, 7200)
	if got := resume(t, film, "film"); got != `{"finished":true,"position_sec":0}` {
		t.Errorf("a film 6 min before its end: %s, want no resume point", got)
	}
	if got := watched(t, "film-viewer", "film"); got != "film" {
		t.Errorf("a film 6 min before its end is not marked watched")
	}

	// An episode 1 min 10 s before its end - past the 60 s the rows used to
	// be finished by, within its last 2 min: finished, watched, and its next
	// one up next, from the start.
	viewer := bearerWith(t, is, "viewer-1", nil)
	post(t, viewer, "s01e01", 1250, 1320)
	if got := resume(t, viewer, "s01e01"); got != `{"finished":true,"position_sec":0}` {
		t.Errorf("an episode in its last 2 min: %s, want no resume point", got)
	}
	if got := watched(t, "viewer-1", "s01e01"); got != "s01e01" {
		t.Errorf("an episode in its last 2 min is not marked watched")
	}
	if got := cards(t, viewer); got != "s01e02@0 up next" {
		t.Errorf("after a finished episode: %q, want the next one up next", got)
	}

	// The next one's own resume point takes over: the viewer was in its
	// middle before they watched the one before it to its end.
	again := bearerWith(t, is, "viewer-2", nil)
	post(t, again, "s01e02", 600, 1320)
	post(t, again, "s01e01", 1250, 1320)
	if got := cards(t, again); got != "s01e02@600" {
		t.Errorf("after a finished episode whose next was begun: %q, want that one at its position", got)
	}
	// A title taken off Continue Watching - saved at its end with dismiss -
	// is gone from it, has no resume point, and is not marked watched: the
	// viewer did not finish it. Its next episode is up next.
	dismissed := bearerWith(t, is, "viewer-4", nil)
	post(t, dismissed, "s01e01", 600, 1320)
	post(t, dismissed, "s01e01", 1320, 1320, `,"dismiss":true`)
	if got := watched(t, "viewer-4", "s01e01"); got != "" {
		t.Errorf("a dismissed episode is marked watched")
	}
	if got := resume(t, dismissed, "s01e01"); got != `{"finished":true,"position_sec":0}` {
		t.Errorf("a dismissed episode: %s, want no resume point", got)
	}
	if got := cards(t, dismissed); got != "s01e02@0 up next" {
		t.Errorf("after a dismissed episode: %q, want the next one up next", got)
	}
	post(t, dismissed, "film", 1000, 7200)
	post(t, dismissed, "film", 7200, 7200, `,"dismiss":true`)
	if got := watched(t, "viewer-4", "film"); got != "" {
		t.Errorf("a dismissed film is marked watched")
	}

	// The next one's own end, finished too, is no resume point: the one after
	// it is up next.
	done := bearerWith(t, is, "viewer-3", nil)
	post(t, done, "s01e02", 1300, 1320)
	post(t, done, "s01e01", 1250, 1320)
	if got := cards(t, done); got != "s01e03@0 up next" {
		t.Errorf("after two finished episodes: %q, want the third up next", got)
	}
}

// A title the player marked watched where its credits begin, and left
// there before its finished end while the play went on saving, is finished:
// a film leaves Continue Watching, an episode gives its place to the next
// one, and a file of two episodes to the episode after it. Started again,
// each comes back.
func TestATitleLeftInItsCreditsLeavesContinueWatching(t *testing.T) {
	st := testStore(t)
	is := newIssuer(t)
	// Episodes of 22 min: their finished end begins at 20:00 (1200 s).
	kat := newFileCatalog(t, map[string][]string{"show": {"S01E01", "S01E02-E03", "S01E04"}}, "film")
	h := filesRouter(t, is, kat.URL, st)

	post := func(t *testing.T, header http.Header, id string, pos, dur int) {
		t.Helper()
		body := fmt.Sprintf(`{"position_sec":%d,"duration_sec":%d}`, pos, dur)
		if w := send(h, "POST", "/api/v1/items/"+id+"/progress", header, body); w.Code != http.StatusNoContent {
			t.Fatalf("%s's progress: %d %s", id, w.Code, w.Body)
		}
	}
	mark := func(t *testing.T, header http.Header, id string) {
		t.Helper()
		if w := do(h, "POST", "/api/v1/me/items/"+id+"/watched", header); w.Code != http.StatusNoContent {
			t.Fatalf("%s watched: %d %s", id, w.Code, w.Body)
		}
	}
	// play is a play from start to left, marked where the credits begin.
	play := func(t *testing.T, header http.Header, id string, credits, left, dur int) {
		t.Helper()
		post(t, header, id, credits-10, dur)
		mark(t, header, id)
		for pos := credits; pos <= left; pos += 10 {
			post(t, header, id, pos, dur)
		}
	}
	cards := func(t *testing.T, header http.Header) string {
		t.Helper()
		var out []string
		for _, c := range continueCards(t, h, header) {
			s := fmt.Sprintf("%s@%d", c.ID, c.PositionSec)
			if c.UpNext {
				s += " up next"
			}
			out = append(out, s)
		}
		return strings.Join(out, ", ")
	}

	// A film of 2 h, its credits at 1:51:40, left at 1:52:10, before the
	// finished end at 1:54:00.
	film := bearerWith(t, is, "film-viewer", nil)
	play(t, film, "film", 6700, 6730, 7200)
	if got := cards(t, film); got != "" {
		t.Errorf("a film left in its credits: %q, want no card", got)
	}
	post(t, film, "film", 600, 7200)
	if got := cards(t, film); got != "film@600" {
		t.Errorf("the film started again: %q, want its card", got)
	}

	// An episode, its credits at 19:00, left at 19:40.
	viewer := bearerWith(t, is, "episode-viewer", nil)
	play(t, viewer, "s01e01", 1140, 1180, 1320)
	if got := cards(t, viewer); got != "s01e02@0 up next" {
		t.Errorf("an episode left in its credits: %q, want the next one up next", got)
	}

	// A file of two episodes, played from its second: the episode after it.
	file := bearerWith(t, is, "file-viewer", nil)
	play(t, file, "s01e03", 2580, 2620, 2700)
	if got := cards(t, file); got != "s01e04@0 up next" {
		t.Errorf("a file left in its credits: %q, want the episode after it", got)
	}
	post(t, file, "s01e03", 120, 2700)
	if got := cards(t, file); got != "s01e02@120" {
		t.Errorf("the file started again: %q, want the holder's card", got)
	}
}
