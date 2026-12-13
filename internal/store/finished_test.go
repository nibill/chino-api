package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A title is finished in its last 5 % or its last 2 minutes, whichever is
// longer, never more than its second half; one of unknown length never.
func TestFinished(t *testing.T) {
	cases := []struct {
		name          string
		position, dur int
		want          bool
	}{
		// A film of 2 h: its last 5 % (6 min) is longer than 2 min.
		{"2 h film, 6 min before its end", 6840, 7200, true},
		{"2 h film, 6 min and 1 s before its end", 6839, 7200, false},
		{"2 h film at its end", 7200, 7200, true},
		{"2 h film past its saved end", 7300, 7200, true},
		// An episode of 22 min: its last 2 min are longer than its last 5 %.
		{"22 min episode, 2 min before its end", 1200, 1320, true},
		{"22 min episode, 2 min and 1 s before its end", 1199, 1320, false},
		// 40 min: 5 % is 2 min, the two the same.
		{"40 min, 2 min before its end", 2280, 2400, true},
		{"40 min, 2 min and 1 s before its end", 2279, 2400, false},
		// A short of 146 s: never more than its second half (73 s).
		{"146 s short at its half", 73, 146, true},
		{"146 s short before its half", 72, 146, false},
		{"146 s short at its first second", 1, 146, false},
		// Unknown length.
		{"no length", 5000, 0, false},
		{"no length, no position", 0, 0, false},
	}
	for _, c := range cases {
		if got := Finished(c.position, c.dur); got != c.want {
			t.Errorf("%s: Finished(%d, %d) = %v, want %v", c.name, c.position, c.dur, got, c.want)
		}
	}
}

// The database decides finished as Finished does, at each second around the
// end of titles short and long; GET progress has no resume point for one,
// and Continue Watching flags it finished.
func TestTheDatabaseFinishesAsFinishedDoes(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-1"
	type row struct {
		id            string
		position, dur int
	}
	var rows []row
	n := 0
	for _, dur := range []int{90, 146, 1320, 2400, 7200} {
		end := dur - finishedTail(dur)
		for _, pos := range []int{end - 2, end - 1, end, end + 1, dur} {
			if pos <= MinResumeSec {
				continue
			}
			n++
			rows = append(rows, row{id: "item-" + strconv.Itoa(n), position: pos, dur: dur})
		}
	}
	for _, r := range rows {
		if err := st.SaveProgress(ctx, user, []string{r.id}, r.position, r.dur); err != nil {
			t.Fatal(err)
		}
	}
	cw, err := st.ListContinueWatching(ctx, user, 100)
	if err != nil {
		t.Fatal(err)
	}
	flagged := map[string]bool{}
	for _, p := range cw {
		flagged[p.ItemID] = p.Finished
	}
	for _, r := range rows {
		want := Finished(r.position, r.dur)
		if got, ok := flagged[r.id]; !ok || got != want {
			t.Errorf("%d of %d s: the database says finished %v (listed %v), Finished %v", r.position, r.dur, got, ok, want)
		}
		pos, err := st.GetProgress(ctx, user, r.id)
		if err != nil {
			t.Fatal(err)
		}
		if want && pos != 0 {
			t.Errorf("%d of %d s: finished, but its resume point is %d", r.position, r.dur, pos)
		}
		if !want && pos != r.position {
			t.Errorf("%d of %d s: its resume point is %d, want the position", r.position, r.dur, pos)
		}
	}

}

// A watched mark finishes a title on Continue Watching only where it is no
// older than its position: marked watched mid-film, it is finished; watched
// to its end and started again later, it is being watched again and comes
// back as a half-watched card, its new position its resume point.
func TestAWatchedTitleStartedAgainComesBackToContinueWatching(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-2"
	// marked watched by the toggle, part way through: finished
	if err := st.SaveProgress(ctx, user, []string{"marked"}, 1800, 6000); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWatched(ctx, user, "marked"); err != nil {
		t.Fatal(err)
	}
	// watched to its end yesterday, started again today
	if err := st.SaveProgress(ctx, user, []string{"again"}, 6000, 6000); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWatched(ctx, user, "again"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx, `UPDATE watched_history SET watched_at = watched_at - interval '1 day' WHERE user_id = $1 AND item_id = 'again'`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx, `UPDATE playback_progress SET updated_at = updated_at - interval '1 day' WHERE user_id = $1 AND item_id = 'again'`, user); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProgress(ctx, user, []string{"again"}, 300, 6000); err != nil {
		t.Fatal(err)
	}
	cw, err := st.ListContinueWatching(ctx, user, 100)
	if err != nil {
		t.Fatal(err)
	}
	finished := map[string]bool{}
	for _, p := range cw {
		finished[p.ItemID] = p.Finished
	}
	if got, ok := finished["marked"]; !ok || !got {
		t.Errorf("marked watched part way: listed %v, finished %v; want listed and finished", ok, got)
	}
	if got, ok := finished["again"]; !ok || got {
		t.Errorf("watched and started again: listed %v, finished %v; want listed, not finished", ok, got)
	}
	if pos, err := st.GetProgress(ctx, user, "again"); err != nil || pos != 300 {
		t.Errorf("watched and started again: resume point %d (%v), want 300", pos, err)
	}
}

// finishedOn is userID's Continue Watching rows: for each listed item
// whether it is finished.
func finishedOn(t *testing.T, st *Store, userID string) map[string]bool {
	t.Helper()
	cw, err := st.ListContinueWatching(context.Background(), userID, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, p := range cw {
		out[p.ItemID] = p.Finished
	}
	return out
}

// isFinished fails t unless userID's item is listed on Continue Watching
// with finished as want, saying when.
func isFinished(t *testing.T, st *Store, userID, item string, want bool, when string) {
	t.Helper()
	got, ok := finishedOn(t, st, userID)[item]
	if !ok || got != want {
		t.Errorf("%s: %s listed %v, finished %v; want listed, finished %v", when, item, ok, got, want)
	}
}

// save is SaveProgress of one position, failing t on an error.
func save(t *testing.T, st *Store, userID string, ids []string, pos, dur int) {
	t.Helper()
	if err := st.SaveProgress(context.Background(), userID, ids, pos, dur); err != nil {
		t.Fatal(err)
	}
}

// markedAt is the time of userID's watched mark of item.
func markedAt(t *testing.T, st *Store, userID, item string) time.Time {
	t.Helper()
	got, err := st.WatchedAtBatch(context.Background(), userID, []string{item})
	if err != nil {
		t.Fatal(err)
	}
	at, ok := got[item]
	if !ok {
		t.Fatalf("%s is not marked watched", item)
	}
	return at
}

// A title the player marked watched where its credits begin, and whose
// play went on saving its position after the mark, is finished where the
// viewer left it before the finished end: the saves of the play that marked
// it move the mark along. A pause in the credits (the same position saved
// again) leaves it finished.
func TestATitleLeftInItsCreditsIsFinished(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-credits"
	// An episode of 47 min: its finished end begins at 44:39 (2679 s); its
	// credits at 44:10.
	ep := []string{"ep"}
	save(t, st, user, ep, 2640, 2820)
	if err := st.MarkWatched(ctx, user, "ep"); err != nil {
		t.Fatal(err)
	}
	isFinished(t, st, user, "ep", true, "marked where the credits begin")
	for _, pos := range []int{2650, 2660, 2670, 2670} {
		save(t, st, user, ep, pos, 2820)
		isFinished(t, st, user, "ep", true, "saved at "+strconv.Itoa(pos)+" after the mark")
	}
	if Finished(2670, 2820) {
		t.Fatal("the test's last position is in the finished end")
	}
}

// A title watched to its end and started again, and played on past its
// half after that, stays one being watched again: the first save of the
// new play leaves the mark behind, and the saves after it have no mark to
// move.
func TestATitleStartedAgainAndPlayedOnStaysACard(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-again"
	save(t, st, user, []string{"film"}, 6000, 6000)
	if err := st.MarkWatched(ctx, user, "film"); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int{60, 3500, 4000, 4010} {
		save(t, st, user, []string{"film"}, pos, 6000)
		isFinished(t, st, user, "film", false, "started again, at "+strconv.Itoa(pos))
	}
}

// A title marked watched by the toggle while its row sits at its first
// seconds, or with no row, and then played from the start, is a card from
// the first save on: a position at the start is not a play gone on from
// the mark. Nor is any position of a title whose length is not known.
func TestATitleMarkedAtItsStartAndThenPlayedIsACard(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-start"
	save(t, st, user, []string{"few"}, 5, 6000)
	save(t, st, user, []string{"no-length"}, 5, 0)
	if err := st.MarkWatched(ctx, user, "few", "none", "no-length"); err != nil {
		t.Fatal(err)
	}
	for id, dur := range map[string]int{"few": 6000, "none": 6000, "no-length": 0} {
		for _, pos := range []int{60, 70, 80} {
			save(t, st, user, []string{id}, pos, dur)
			isFinished(t, st, user, id, false, "marked at the start, then played to "+strconv.Itoa(pos))
		}
	}
}

// A title marked watched by the toggle over a row of an earlier play late
// in it, and started again from the start later, is a card: the lower
// position starts it again.
func TestATitleMarkedOverAStaleRowAndStartedAgainIsACard(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-stale"
	save(t, st, user, []string{"stale"}, 5000, 6000)
	if _, err := st.p.Exec(ctx, `UPDATE playback_progress SET updated_at = updated_at - interval '2 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWatched(ctx, user, "stale"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx, `UPDATE watched_history SET watched_at = watched_at - interval '1 day' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	isFinished(t, st, user, "stale", true, "marked by the toggle")
	for _, pos := range []int{60, 70, 80} {
		save(t, st, user, []string{"stale"}, pos, 6000)
		isFinished(t, st, user, "stale", false, "started again, at "+strconv.Itoa(pos))
	}
}

// The positions and the mark a phone kept without a connection, sent later
// with their ages, finish a title left in its credits as the live ones do;
// the mark moves to the position's time, and only for the ids the write was
// written for: a newer row another device wrote meanwhile keeps its mark.
func TestAQueuedPlayLeftInItsCreditsIsFinished(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-queued"
	ids := []string{"q1", "q2"}
	played := func(pos int, ago time.Duration) []string {
		t.Helper()
		won, err := st.SaveProgressPlayed(ctx, user, ids, pos, 2820, ago)
		if err != nil {
			t.Fatal(err)
		}
		return won
	}
	played(2640, 40*time.Second)
	if err := st.MarkWatchedPlayed(ctx, user, 35*time.Second, ids...); err != nil {
		t.Fatal(err)
	}
	played(2650, 30*time.Second)
	for _, id := range ids {
		isFinished(t, st, user, id, true, "a queued save after the queued mark")
	}
	// The TV saves q2 just now; the phone's later second comes in after it.
	save(t, st, user, []string{"q2"}, 2655, 2820)
	q2 := markedAt(t, st, user, "q2")
	if won := played(2660, 20*time.Second); strings.Join(won, " ") != "q1" {
		t.Fatalf("the queued save was written for %v, want q1 alone", won)
	}
	if got := markedAt(t, st, user, "q2"); !got.Equal(q2) {
		t.Errorf("a queued save not written for q2 moved its mark: %v, was %v", got, q2)
	}
	var saved time.Time
	if err := st.p.QueryRow(ctx, `SELECT updated_at FROM playback_progress WHERE user_id = $1 AND item_id = 'q1'`, user).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "q1"); !got.Equal(saved) {
		t.Errorf("q1's mark is at %v, want the queued position's time %v", got, saved)
	}
	for _, id := range ids {
		isFinished(t, st, user, id, true, "left in the credits")
	}
}

// The episodes of one file, saved and marked together, are finished
// together where the file is left in its credits, and started again
// together.
func TestTheEpisodesOfOneFileLeftInItsCreditsAreFinishedTogether(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-file"
	file := []string{"e15", "e16"}
	save(t, st, user, file, 2600, 2820)
	if err := st.MarkWatched(ctx, user, file...); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int{2610, 2620} {
		save(t, st, user, file, pos, 2820)
	}
	for _, id := range file {
		isFinished(t, st, user, id, true, "the file left in its credits")
	}
	if a, b := markedAt(t, st, user, "e15"), markedAt(t, st, user, "e16"); !a.Equal(b) {
		t.Errorf("the file's marks moved apart: %v, %v", a, b)
	}
	save(t, st, user, file, 60, 2820)
	for _, id := range file {
		isFinished(t, st, user, id, false, "the file started again")
	}
}

// Migration 011 heals the rows of a play that went on saving after its mark
// - had it run on from the mark, the mark sat in the title's second half -
// and leaves a title started again after the mark, a pause in the credits
// longer than that, one whose length is not known, and a mark no older than
// its row.
func TestTheMigrationFinishesTheRowsOfTheSamePlay(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-migrated"
	rows := []struct {
		id            string
		pos, dur      int
		markedBefore  string // the mark, this long before the row's time
		want, changed bool
	}{
		// The mark at 44:10, left 60 s later at 44:30.
		{"same-play", 2670, 2820, "60 seconds", true, true},
		// A pause in the credits: the mark at 2650, the close 10 min later.
		{"paused", 2670, 2820, "600 seconds", true, true},
		// A pause longer than the stretch from the half to the mark: left.
		{"paused-long", 2670, 2820, "2000 seconds", false, false},
		// Watched to its end yesterday, started again today.
		{"again", 300, 6000, "1 day", false, false},
		// Started again a minute after the mark and played on past the half.
		{"again-at-once", 4000, 6000, "4060 seconds", false, false},
		// No length.
		{"no-length", 2670, 0, "60 seconds", false, false},
		// Marked by the toggle after the row: finished as it is.
		{"marked-after", 1800, 6000, "-60 seconds", true, false},
		{"marked-after-late", 4000, 6000, "-60 seconds", true, false},
	}
	for _, r := range rows {
		if _, err := st.p.Exec(ctx,
			`INSERT INTO playback_progress (user_id, item_id, position_sec, duration_sec, updated_at)
			 VALUES ($1, $2, $3, $4, now() - interval '1 hour')`, user, r.id, r.pos, r.dur); err != nil {
			t.Fatal(err)
		}
		if _, err := st.p.Exec(ctx,
			`INSERT INTO watched_history (user_id, item_id, watched_at)
			 VALUES ($1, $2, now() - interval '1 hour' - $3::interval)`, user, r.id, r.markedBefore); err != nil {
			t.Fatal(err)
		}
	}
	before := map[string]time.Time{}
	for _, r := range rows {
		before[r.id] = markedAt(t, st, user, r.id)
		if r.changed {
			isFinished(t, st, user, r.id, false, "before the migration")
		}
	}
	body, err := migrationsFS.ReadFile("migrations/011_watched_mark_of_the_same_play.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx, string(body)); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		isFinished(t, st, user, r.id, r.want, "after the migration")
		if moved := !markedAt(t, st, user, r.id).Equal(before[r.id]); moved != r.changed {
			t.Errorf("%s: mark moved %v, want %v", r.id, moved, r.changed)
		}
	}
}
