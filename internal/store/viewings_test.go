package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// viewingsOf is userID's viewings, newest first, as "item" strings, with
// their times.
func viewingsOf(t *testing.T, st *Store, userID string) ([]string, []time.Time) {
	t.Helper()
	rows, err := st.ListViewings(context.Background(), userID, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	var at []time.Time
	for _, r := range rows {
		items = append(items, r.ItemID)
		at = append(at, r.WatchedAt)
	}
	return items, at
}

func marks(t *testing.T, st *Store, userID string) int {
	t.Helper()
	var n int
	if err := st.p.QueryRow(context.Background(), `SELECT count(*) FROM watched_history WHERE user_id = $1`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Watching a title three times leaves three viewings, newest first, and one
// watched mark, at the last time.
func TestEveryViewingOfATitleIsKept800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := st.MarkWatched(ctx, "anna", "m1"); err != nil {
			t.Fatal(err)
		}
	}
	items, at := viewingsOf(t, st, "anna")
	if got := strings.Join(items, " "); got != "m1 m1 m1" {
		t.Fatalf("viewings %q, want three of m1", got)
	}
	if at[0].Before(at[1]) || at[1].Before(at[2]) {
		t.Errorf("viewings not newest first: %v", at)
	}
	if n := marks(t, st, "anna"); n != 1 {
		t.Errorf("%d marks, want 1", n)
	}
	if mark := markedAt(t, st, "anna", "m1"); !mark.Equal(at[0]) {
		t.Errorf("mark at %v, newest viewing at %v", mark, at[0])
	}
}

// Viewings are listed newest first across titles, by the time of the
// viewing, whatever the order they were written in.
func TestViewingsAreNewestFirstAcrossTitles800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, w := range []struct {
		item string
		ago  time.Duration
	}{{"m1", 72 * time.Hour}, {"m2", 24 * time.Hour}, {"m1", 48 * time.Hour}} {
		if err := st.MarkWatchedPlayed(ctx, "anna", w.ago, w.item); err != nil {
			t.Fatal(err)
		}
	}
	items, _ := viewingsOf(t, st, "anna")
	if got := strings.Join(items, " "); got != "m2 m1 m1" {
		t.Errorf("viewings %q, want m2 m1 m1", got)
	}
	// A page of them.
	page, err := st.ListViewings(ctx, "anna", 1, 1)
	if err != nil || len(page) != 1 || page[0].ItemID != "m1" {
		t.Errorf("second page of one: %v (%v)", page, err)
	}
}

// Another account's viewings are not listed.
func TestAnotherAccountsViewingsAreNotListed800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.MarkWatched(ctx, "anna", "m1"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWatched(ctx, "ben", "m2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := viewingsOf(t, st, "anna"); strings.Join(got, " ") != "m1" {
		t.Errorf("anna's viewings %v, want m1 only", got)
	}
	if got, _ := viewingsOf(t, st, "ben"); strings.Join(got, " ") != "m2" {
		t.Errorf("ben's viewings %v, want m2 only", got)
	}
	if got, _ := viewingsOf(t, st, "cara"); len(got) != 0 {
		t.Errorf("an account with none lists %v", got)
	}
}

// Taking the mark off removes none of the viewings; marking by hand again
// adds one (the rule: a mark made adds a viewing, taking it off removes
// none), and the mark itself is as it was.
func TestUnmarkingLeavesTheViewings800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := st.MarkWatched(ctx, "anna", "m1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UnmarkWatched(ctx, "anna", "m1"); err != nil {
		t.Fatal(err)
	}
	if n := marks(t, st, "anna"); n != 0 {
		t.Errorf("%d marks after unmarking, want 0", n)
	}
	if got, _ := viewingsOf(t, st, "anna"); len(got) != 2 {
		t.Errorf("viewings after unmarking: %v, want two", got)
	}
	if err := st.MarkWatched(ctx, "anna", "m1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := viewingsOf(t, st, "anna"); len(got) != 3 {
		t.Errorf("viewings after marking again: %v, want three", got)
	}
	markedAt(t, st, "anna", "m1")
}

// One play, which the player marks where its credits begin and again with
// every position it saves after, is one viewing; the title played again is
// another.
func TestOnePlayIsOneViewing800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	play := func() {
		t.Helper()
		for _, pos := range []int{5300, 5330, 5360} {
			save(t, st, "anna", []string{"m1"}, pos, 5400)
			if err := st.MarkWatched(ctx, "anna", "m1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	play()
	if got, _ := viewingsOf(t, st, "anna"); len(got) != 1 {
		t.Fatalf("one play: viewings %v, want one", got)
	}
	// Started again from its beginning, and finished.
	save(t, st, "anna", []string{"m1"}, 60, 5400)
	play()
	if got, _ := viewingsOf(t, st, "anna"); len(got) != 2 {
		t.Errorf("two plays: viewings %v, want two", got)
	}
}

// Each existing mark becomes one viewing, at its time, and the migration
// run again adds none.
func TestTheMigrationMakesEachMarkAViewing800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if _, err := st.p.Exec(ctx, `DELETE FROM viewings`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx,
		`INSERT INTO watched_history (user_id, item_id, watched_at) VALUES
		   ('anna', 'm1', '2026-11-11 20:00'), ('anna', 'm2', '2026-11-12 21:30'), ('ben', 'm1', '2026-12-03 19:15')`); err != nil {
		t.Fatal(err)
	}
	body, err := migrationsFS.ReadFile("migrations/015_viewings.sql")
	if err != nil {
		t.Fatal(err)
	}
	for run := 0; run < 2; run++ {
		if _, err := st.p.Exec(ctx, string(body)); err != nil {
			t.Fatal(err)
		}
		rows, err := st.ListViewings(ctx, "anna", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ItemID != "m2" || rows[1].ItemID != "m1" ||
			rows[0].WatchedAt.Format("2006-01-02 15:04") != "2026-11-12 21:30" ||
			rows[1].WatchedAt.Format("2006-01-02 15:04") != "2026-11-11 20:00" {
			t.Errorf("run %d: anna's viewings %v", run, rows)
		}
		if got, _ := viewingsOf(t, st, "ben"); len(got) != 1 {
			t.Errorf("run %d: ben's viewings %v, want one", run, got)
		}
	}
	if n := marks(t, st, "anna"); n != 2 {
		t.Errorf("the migration changed the marks: %d, want 2", n)
	}
}

// An account's deletion takes its viewings and no other account's.
func TestDeletingAnAccountDeletesItsViewings800(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, u := range []string{"kid-1", "parent-1"} {
		for i := 0; i < 2; i++ {
			if err := st.MarkWatched(ctx, u, "m1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	d, err := st.DeleteUserData(ctx, "kid-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rollbackOf(d))
	if err := d.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := viewingsOf(t, st, "kid-1"); len(got) != 2 {
		t.Errorf("rolled back, viewings %v, want two", got)
	}
	d, err = st.DeleteUserData(ctx, "kid-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rollbackOf(d))
	if err := d.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := viewingsOf(t, st, "kid-1"); len(got) != 0 {
		t.Errorf("deleted, viewings %v, want none", got)
	}
	if got, _ := viewingsOf(t, st, "parent-1"); len(got) != 2 {
		t.Errorf("another account's viewings %v, want two", got)
	}
}
