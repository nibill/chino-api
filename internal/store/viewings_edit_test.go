package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// viewingIDs are the ids of userID's viewings of item, newest first.
func viewingIDs(t *testing.T, st *Store, userID, item string) []int64 {
	t.Helper()
	all, err := st.AllViewings(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, v := range all {
		if v.ItemID == item {
			ids = append(ids, v.ID)
		}
	}
	return ids
}

func markedAbsent(t *testing.T, st *Store, userID, item string) bool {
	t.Helper()
	got, err := st.WatchedAtBatch(context.Background(), userID, []string{item})
	if err != nil {
		t.Fatal(err)
	}
	_, ok := got[item]
	return !ok
}

// 16.C31: the mark follows the newest viewing. Moving the newest back makes
// the older the newest, so the mark takes its time; moving one that is not
// the newest leaves the mark; moving the older past the newest makes it the
// mark. A viewing of a title unmarked (viewings are kept) gets no mark.
func Test16C31TheMarkFollowsTheNewestViewing(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 12, 0, 0, 0, time.UTC) }
	for _, at := range []time.Time{day(3, 1), day(5, 1)} {
		if err := st.MarkWatchedOn(ctx, "anna", at, "m1"); err != nil {
			t.Fatal(err)
		}
	}
	ids := viewingIDs(t, st, "anna", "m1") // newest first: May, March
	if len(ids) != 2 {
		t.Fatalf("viewings %v, want 2", ids)
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(day(5, 1)) {
		t.Fatalf("mark at %v, want May", got)
	}

	// The newest moved back before the older: the March one is the newest.
	if err := st.MoveViewing(ctx, "anna", ids[0], day(2, 1)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(day(3, 1)) {
		t.Errorf("mark at %v after moving the newest back, want 1 March", got)
	}
	// The one that is not the newest moved: the mark stays.
	if err := st.MoveViewing(ctx, "anna", ids[0], day(1, 15)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(day(3, 1)) {
		t.Errorf("mark at %v after moving an older viewing, want 1 March", got)
	}
	// The older moved forward past the newest: the mark takes it.
	if err := st.MoveViewing(ctx, "anna", ids[1], day(6, 1)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(day(6, 1)) {
		t.Errorf("mark at %v after moving a viewing forward, want 1 June", got)
	}
	// Never later than now.
	if err := st.MoveViewing(ctx, "anna", ids[1], time.Now().AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, "anna", "m1"); got.After(time.Now().Add(time.Minute)) {
		t.Errorf("mark at %v, in the future", got)
	}

	// A title unmarked keeps its viewings; changing one makes no mark.
	if err := st.MarkWatchedOn(ctx, "anna", day(4, 1), "m2"); err != nil {
		t.Fatal(err)
	}
	if err := st.UnmarkWatched(ctx, "anna", "m2"); err != nil {
		t.Fatal(err)
	}
	if err := st.MoveViewing(ctx, "anna", viewingIDs(t, st, "anna", "m2")[0], day(4, 2)); err != nil {
		t.Fatal(err)
	}
	if !markedAbsent(t, st, "anna", "m2") {
		t.Error("moving a viewing of an unmarked title made a mark")
	}
}

// 16.C31: deleting the newest viewing moves the mark to the next; deleting
// the last takes the mark off; the viewings of another item stay.
func Test16C31DeletingAViewingMovesOrTakesOffTheMark(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	older := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{older, newer} {
		if err := st.MarkWatchedOn(ctx, "anna", at, "m1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.MarkWatchedOn(ctx, "anna", newer, "m2"); err != nil {
		t.Fatal(err)
	}
	ids := viewingIDs(t, st, "anna", "m1")
	if err := st.DeleteViewing(ctx, "anna", ids[0]); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(older) {
		t.Errorf("mark at %v after deleting the newest, want the older %v", got, older)
	}
	if err := st.DeleteViewing(ctx, "anna", ids[1]); err != nil {
		t.Fatal(err)
	}
	if !markedAbsent(t, st, "anna", "m1") {
		t.Error("the mark stays with no viewing left")
	}
	if n := len(viewingIDs(t, st, "anna", "m1")); n != 0 {
		t.Errorf("%d viewings left of m1", n)
	}
	if got := markedAt(t, st, "anna", "m2"); !got.Equal(newer) || len(viewingIDs(t, st, "anna", "m2")) != 1 {
		t.Errorf("another item was touched: mark %v", got)
	}
}

// 16.C31: an id the account does not have is ErrViewingNotFound, whether it
// is none or another account's, and the other account's viewing is intact.
func Test16C31AViewingOfAnotherAccountOrNoneIsNotFound(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if err := st.MarkWatchedOn(ctx, "anna", at, "m1"); err != nil {
		t.Fatal(err)
	}
	id := viewingIDs(t, st, "anna", "m1")[0]
	for name, err := range map[string]error{
		"move of another's":   st.MoveViewing(ctx, "bob", id, at.AddDate(0, 1, 0)),
		"delete of another's": st.DeleteViewing(ctx, "bob", id),
		"move of none":        st.MoveViewing(ctx, "anna", id+1000, at),
		"delete of none":      st.DeleteViewing(ctx, "anna", id+1000),
	} {
		if !errors.Is(err, ErrViewingNotFound) {
			t.Errorf("%s: %v, want ErrViewingNotFound", name, err)
		}
	}
	if got := markedAt(t, st, "anna", "m1"); !got.Equal(at) || len(viewingIDs(t, st, "anna", "m1")) != 1 {
		t.Errorf("anna's viewing changed: mark %v", got)
	}
}

// newestViewingAt is the time of the newest viewing of item.
func newestViewingAt(t *testing.T, st *Store, userID, item string) time.Time {
	t.Helper()
	items, at := viewingsOf(t, st, userID)
	for i, it := range items {
		if it == item {
			return at[i]
		}
	}
	t.Fatalf("no viewing of %s", item)
	return time.Time{}
}

// 16.C31: a play's mark can be later than its viewing (the saves after the
// mark move it along, markGoesOn), and Continue Watching counts a mark only
// if it is no older than the position. Changing a viewing that is not the
// newest leaves that mark exactly where it is, and the title stays finished;
// only a change of the newest viewing moves the mark, to the then newest.
func Test16C31AMarkLaterThanItsViewingStaysUnlessTheNewestChanges(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-c31"
	ep := []string{"ep"}
	save(t, st, user, ep, 2640, 2820)
	if err := st.MarkWatched(ctx, user, "ep"); err != nil {
		t.Fatal(err)
	}
	save(t, st, user, ep, 2650, 2820) // the play goes on: the mark moves along
	save(t, st, user, ep, 2660, 2820)
	old := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if err := st.MarkWatchedOn(ctx, user, old, "ep"); err != nil {
		t.Fatal(err)
	}
	mark := markedAt(t, st, user, "ep")
	newest := newestViewingAt(t, st, user, "ep")
	if !mark.After(newest) {
		t.Fatalf("setup: mark %v is not later than its newest viewing %v", mark, newest)
	}
	isFinished(t, st, user, "ep", true, "after the play and an older viewing")
	ids := viewingIDs(t, st, user, "ep") // newest first: the play's, March
	if len(ids) != 2 {
		t.Fatalf("viewings %v", ids)
	}

	// (a) the older viewing changes, then is deleted: the mark is untouched.
	if err := st.MoveViewing(ctx, user, ids[1], old.AddDate(0, -1, 0)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "ep"); !got.Equal(mark) {
		t.Errorf("mark %v after moving an older viewing, want %v", got, mark)
	}
	isFinished(t, st, user, "ep", true, "after moving an older viewing")
	if err := st.MoveViewing(ctx, user, ids[1], old); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "ep"); !got.Equal(mark) {
		t.Errorf("mark %v after moving it again, want %v", got, mark)
	}

	// (b) the newest viewing moves back: the mark follows the then newest.
	if err := st.MoveViewing(ctx, user, ids[0], old.AddDate(0, -2, 0)); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "ep"); !got.Equal(old) {
		t.Errorf("mark %v after moving the newest back, want %v", got, old)
	}
	// And a new newest deleted: the mark follows again.
	if err := st.DeleteViewing(ctx, user, ids[1]); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "ep"); !got.Equal(old.AddDate(0, -2, 0)) {
		t.Errorf("mark %v after deleting the newest, want %v", got, old.AddDate(0, -2, 0))
	}
}

// 16.C31: deleting a viewing that is not the newest leaves a mark that is
// later than its viewing where it is.
func Test16C31DeletingAnOlderViewingLeavesTheMark(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	user := "viewer-c31-del"
	save(t, st, user, []string{"ep"}, 2640, 2820)
	if err := st.MarkWatched(ctx, user, "ep"); err != nil {
		t.Fatal(err)
	}
	save(t, st, user, []string{"ep"}, 2650, 2820)
	if err := st.MarkWatchedOn(ctx, user, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), "ep"); err != nil {
		t.Fatal(err)
	}
	mark := markedAt(t, st, user, "ep")
	ids := viewingIDs(t, st, user, "ep")
	if err := st.DeleteViewing(ctx, user, ids[1]); err != nil {
		t.Fatal(err)
	}
	if got := markedAt(t, st, user, "ep"); !got.Equal(mark) {
		t.Errorf("mark %v after deleting an older viewing, want %v", got, mark)
	}
	isFinished(t, st, user, "ep", true, "after deleting an older viewing")
}
