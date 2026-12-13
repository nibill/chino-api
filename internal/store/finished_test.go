package store

import (
	"context"
	"strconv"
	"strings"
	"sync"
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

// A play a phone kept without a connection and left in its credits is
// finished once the phone sends it as it does: the play's last position,
// with its age, first, and the watched mark, older than it, after it. The
// mark joins the position of its play, whatever row the title had before.
// A title the phone played again from its start after the mark, one paused
// in its credits for long, and one of unknown length keep their card.
func TestAQueuedPlayLeftInItsCreditsIsFinished(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		before int // the row before the phone went offline; -1 none
	}{
		{"no row", -1}, {"a row in the first half", 600}, {"a row in the second half", 2600},
	} {
		user := "viewer-queued-" + strings.ReplaceAll(c.name, " ", "-")
		ids := []string{"q1", "q2"}
		if c.before >= 0 {
			save(t, st, user, ids, c.before, 2820)
			if _, err := st.p.Exec(ctx, `UPDATE playback_progress SET updated_at = updated_at - interval '2 hours' WHERE user_id = $1`, user); err != nil {
				t.Fatal(err)
			}
		}
		// Marked at 44:10, 90 s ago; left at 44:30, 70 s ago.
		if won, err := st.SaveProgressPlayed(ctx, user, ids, 2670, 2820, 70*time.Second); err != nil || len(won) != 2 {
			t.Fatalf("%s: the queued position was written for %v (%v)", c.name, won, err)
		}
		if err := st.MarkWatchedPlayed(ctx, user, 90*time.Second, ids...); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			isFinished(t, st, user, id, true, c.name+": queued as the phone sends it")
		}
	}

	// Cards, all offline: left in the credits, then played again from the
	// start to 30:00 (the mark an hour ago, the position 20 min ago); paused
	// in the credits longer than the stretch from the half to the mark (the
	// mark at 44:10, left at 44:30 half an hour later); a title whose length
	// is not known.
	user := "viewer-queued-cards"
	for _, c := range []struct {
		id              string
		pos, dur        int
		left, markedAgo time.Duration
	}{
		{"again", 1800, 2820, 20 * time.Minute, time.Hour},
		{"paused", 2670, 2820, 90 * time.Second, 30*time.Minute + 110*time.Second},
		{"no-length", 2670, 0, 70 * time.Second, 90 * time.Second},
	} {
		if _, err := st.SaveProgressPlayed(ctx, user, []string{c.id}, c.pos, c.dur, c.left); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkWatchedPlayed(ctx, user, c.markedAgo, c.id); err != nil {
			t.Fatal(err)
		}
		isFinished(t, st, user, c.id, false, c.id+": queued, not of the mark's play")
	}
}

// A position the phone kept comes in after the TV has gone on in the same
// file's credits: it is not written for the rows the TV wrote later, and it
// moves no mark of theirs; where it is written, a mark newer than it stays
// where it is; the phone's mark, older, changes nothing.
func TestALateQueuedPositionMovesNoMarkOfANewerRow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-two-devices"
	ids := []string{"q1", "q2"}
	save(t, st, user, ids, 2640, 2820)
	if _, err := st.p.Exec(ctx, `UPDATE playback_progress SET updated_at = updated_at - interval '1 minute' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWatched(ctx, user, ids...); err != nil {
		t.Fatal(err)
	}
	save(t, st, user, []string{"q2"}, 2650, 2820)
	q1, q2 := markedAt(t, st, user, "q1"), markedAt(t, st, user, "q2")
	// The phone's position is further on, and older.
	won, err := st.SaveProgressPlayed(ctx, user, ids, 2655, 2820, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(won, " ") != "q1" {
		t.Fatalf("the queued position was written for %v, want q1 alone", won)
	}
	if got := markedAt(t, st, user, "q2"); !got.Equal(q2) {
		t.Errorf("a queued position not written for q2 moved its mark: %v, was %v", got, q2)
	}
	if got := markedAt(t, st, user, "q1"); !got.Equal(q1) {
		t.Errorf("a queued position older than q1's mark moved it: %v, was %v", got, q1)
	}
	if err := st.MarkWatchedPlayed(ctx, user, 30*time.Second, ids...); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "q2"); !got.Equal(q2) {
		t.Errorf("an older queued mark moved q2's: %v, was %v", got, q2)
	}
	for _, id := range ids {
		isFinished(t, st, user, id, true, "two devices in the credits")
	}
}

// A mark whose transaction began before a save of the same play, which is
// written first, joins that save: it waits for the save's row, and is then
// older than it. The play left in its credits after that is finished.
func TestAMarkThatLostARaceWithASaveJoinsIt(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-race"
	save(t, st, user, []string{"ep"}, 2640, 2820)
	// The save holds the row.
	saving, err := st.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = saving.Rollback(ctx) }()
	if _, err := saving.Exec(ctx, `SELECT 1 FROM playback_progress WHERE user_id = $1 FOR UPDATE`, user); err != nil {
		t.Fatal(err)
	}
	var holder int
	if err := saving.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	// The mark begins, at a time before the save is written.
	marked := make(chan error, 1)
	go func() { marked <- st.MarkWatched(ctx, user, "ep") }()
	deadline := time.Now().Add(10 * time.Second)
	var waiting bool
	for !waiting && time.Now().Before(deadline) {
		select {
		case err := <-marked:
			marked <- err
			waiting = true // done without waiting for the row
		default:
			if err := st.p.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::integer = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !waiting {
		t.Fatal("the mark neither waited for the row nor ended")
	}
	time.Sleep(20 * time.Millisecond)
	// The save is written after the mark's transaction began, and first.
	if _, err := saving.Exec(ctx,
		`UPDATE playback_progress SET position_sec = 2650, updated_at = clock_timestamp() WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	if err := saving.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-marked; err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int{2660, 2670} {
		save(t, st, user, []string{"ep"}, pos, 2820)
	}
	isFinished(t, st, user, "ep", true, "a mark that lost a race with a save, then left in the credits")
}

// Marks, unmarks and saves of a file of two episodes at once, the holder's
// id sorting after the covered one's, never deadlock: each write takes the
// file's rows in the order of their ids before it writes a mark.
func TestMarksAndSavesOfAFileAtOnceDoNotDeadlock(t *testing.T) {
	st := testStoreSized(t, 24)
	ctx := context.Background()
	file := []string{"zz-holder", "aa-covered"}
	var mu sync.Mutex
	failed := map[string]int{}
	note := func(err error) {
		if err != nil {
			mu.Lock()
			failed[err.Error()]++
			mu.Unlock()
		}
	}
	stop := time.Now().Add(60 * time.Second)
	for i := 0; i < 120 && time.Now().Before(stop); i++ {
		user := "viewer-at-once-" + strconv.Itoa(i)
		save(t, st, user, file, 2640, 2820)
		if err := st.MarkWatched(ctx, user, file...); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for k := 0; k < 3; k++ {
			wg.Add(4)
			go func() { defer wg.Done(); note(st.MarkWatched(ctx, user, file...)) }()
			go func() { defer wg.Done(); note(st.MarkWatchedPlayed(ctx, user, time.Millisecond, file...)) }()
			go func(k int) { defer wg.Done(); note(st.SaveProgress(ctx, user, file, 2650+k, 2820)) }(k)
			go func(k int) {
				defer wg.Done()
				_, err := st.SaveProgressPlayed(ctx, user, file, 2649, 2820, time.Millisecond)
				note(err)
			}(k)
		}
		for k := 0; k < 3; k++ {
			wg.Add(1)
			go func() { defer wg.Done(); note(st.UnmarkWatched(ctx, user, file...)) }()
		}
		wg.Wait()
	}
	if len(failed) > 0 {
		t.Errorf("writes failed: %v", failed)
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
