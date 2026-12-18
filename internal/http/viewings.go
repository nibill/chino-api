package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// 16.C29: the watch history by month. Both routes work on the account's
// viewings (store.AllViewings), one for each time a title was watched, and
// on what katalog-api says of each title for this viewer: its kind (movie,
// episode, ...), and "" where it serves the viewer no title (gone, or above
// the viewer's cap). A viewing of such a title is neither listed nor counted,
// so a month's count is the number of rows the list gives for it. Where
// katalog-api fails for any title, the answer is 502: never a count of some.

const (
	historyAll    = "all"
	historyMovies = "movies"
	historyShows  = "shows"

	errHistoryKind  = "kind is all, movies or shows"
	errHistoryZone  = "tz is an IANA time zone name, such as Europe/Zurich"
	errHistoryMonth = "month is a month, YYYY-MM"

	// kindBatch is how many titles one call of katalog.Client.Kinds is asked
	// about: the most it asks katalog-api in one call.
	kindBatch = 500
)

// historyKind is r's kind parameter (all where it has none or an empty one);
// it answers 400 and is false for another value or for one given twice.
func historyKind(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !once(w, r, "kind", errHistoryKind) {
		return "", false
	}
	switch kind := r.URL.Query().Get("kind"); kind {
	case "", historyAll:
		return historyAll, true
	case historyMovies, historyShows:
		return kind, true
	}
	http.Error(w, errHistoryKind, http.StatusBadRequest)
	return "", false
}

// historyZone is r's tz parameter, the viewer's IANA time zone. The app
// sends it with every request, so one without it is refused (400), as is a
// name that is no zone, "Local" or one given twice.
func historyZone(w http.ResponseWriter, r *http.Request) (*time.Location, bool) {
	if !once(w, r, "tz", errHistoryZone) {
		return nil, false
	}
	name := r.URL.Query().Get("tz")
	if name != "" && name != "Local" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc, true
		}
	}
	http.Error(w, errHistoryZone, http.StatusBadRequest)
	return nil, false
}

// historyHas reports whether a title of katalog-api's type typ is of kind:
// movies are movies, shows are episodes, all is every title it serves (typ is
// "" for one it serves the viewer none of).
func historyHas(kind, typ string) bool {
	switch {
	case typ == "":
		return false
	case kind == historyMovies:
		return typ == kindMovie
	case kind == historyShows:
		return typ == "episode"
	}
	return true
}

// visibleViewings is the viewings of all that katalog-api serves the viewer a
// title of and that are of kind, newest first. It is false once it has
// answered: 502 where katalog-api did not say the kind of every title.
func visibleViewings(w http.ResponseWriter, r *http.Request, kc *katalog.Client, all []store.Viewing, kind string) ([]store.Viewing, bool) {
	var ids []string
	seen := map[string]bool{}
	for _, v := range all {
		if !seen[v.ItemID] {
			seen[v.ItemID] = true
			ids = append(ids, v.ItemID)
		}
	}
	kinds := make(map[string]string, len(ids))
	for len(ids) > 0 {
		batch := ids[:min(len(ids), kindBatch)]
		ids = ids[len(batch):]
		got, err := kc.Kinds(r.Context(), bearerFrom(r), batch)
		if err == nil {
			for _, id := range batch {
				typ, said := got[id]
				if !said {
					err = fmt.Errorf("katalog kinds: no kind said for %s", id)
					break
				}
				kinds[id] = typ
			}
		}
		if err != nil {
			logFailure(r, "katalog-api", "the kinds of the history's titles", err)
			http.Error(w, errCatalog, http.StatusBadGateway)
			return nil, false
		}
	}
	out := all[:0]
	for _, v := range all {
		if historyHas(kind, kinds[v.ItemID]) {
			out = append(out, v)
		}
	}
	return out, true
}

type viewingMonth struct {
	Month string `json:"month"`
	Count int    `json:"count"`
}

// listViewingMonths answers GET /me/viewings/months?kind=all|movies|shows&tz=:
// the months in which the viewer watched, with how many viewings each holds
// under the choice, newest month first, a month of none left out. The month
// of a viewing is that of the viewer's time zone.
func listViewingMonths(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		kind, good := historyKind(w, r)
		if !good {
			return
		}
		loc, good := historyZone(w, r)
		if !good {
			return
		}
		all, err := st.AllViewings(r.Context(), userID)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		rows, good := visibleViewings(w, r, kc, all, kind)
		if !good {
			return
		}
		months := []viewingMonth{}
		for _, v := range rows { // newest first, so the months come so
			m := v.WatchedAt.In(loc).Format("2006-01")
			if n := len(months); n > 0 && months[n-1].Month == m {
				months[n-1].Count++
			} else {
				months = append(months, viewingMonth{Month: m, Count: 1})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"months": months})
	}
}

// viewingRow is a row of the history: the title as /me/watched gives it
// (its own id is the title's), and viewing_id, the id of the viewing that
// PATCH and DELETE /me/viewings/{viewingId} name (16.C31).
type viewingRow struct {
	watchedItem
	ViewingID int64 `json:"viewing_id"`
}

// listViewings answers GET /me/viewings?month=YYYY-MM&kind=&tz=&limit=&offset=:
// one month's viewings under the choice, newest first, one row for each
// viewing (a title watched twice is two rows), each as an item of
// /me/watched with watched_at in the viewer's zone (RFC 3339 with its offset,
// Z for UTC), and count, the month's number of viewings under the choice
// across all pages. limit and offset are as /me/watched's.
func listViewings(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		kind, good := historyKind(w, r)
		if !good {
			return
		}
		loc, good := historyZone(w, r)
		if !good {
			return
		}
		if !once(w, r, "month", errHistoryMonth) {
			return
		}
		first, err := time.ParseInLocation("2006-01", r.URL.Query().Get("month"), loc)
		if err != nil || first.Format("2006-01") != r.URL.Query().Get("month") {
			http.Error(w, errHistoryMonth, http.StatusBadRequest)
			return
		}
		// The month in the viewer's zone: from its first instant to the next
		// month's, so that only this month's titles are asked of katalog-api.
		next := first.AddDate(0, 1, 0)
		limit := 60
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
				limit = n
			}
		}
		offset := 0
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		month, err := st.ViewingsBetween(r.Context(), userID, first, next)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		rows, good := visibleViewings(w, r, kc, month, kind)
		if !good {
			return
		}
		count := len(rows)
		rows = rows[min(offset, count):]
		rows = rows[:min(limit, len(rows))]

		out := make([]viewingRow, len(rows))
		failed := make([]error, len(rows))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 6)
		for i, row := range rows {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, row store.Viewing) {
				defer wg.Done()
				defer func() { <-sem }()
				item, err := kc.GetItem(r.Context(), bearerFrom(r), row.ItemID)
				if err == nil && item == nil {
					err = fmt.Errorf("katalog item(%s): served as a kind, then not", row.ItemID)
				}
				if err != nil {
					failed[i] = err
					return
				}
				out[i] = viewingRow{
					watchedItem: watchedItem{Item: *item, WatchedAt: row.WatchedAt.In(loc).Format(time.RFC3339)},
					ViewingID:   row.ID,
				}
			}(i, row)
		}
		wg.Wait()
		for _, err := range failed {
			if err != nil {
				// A row the count holds that cannot be given is a failure,
				// not a row left out: the count would not be the rows.
				logFailure(r, "katalog-api", "an item of the history", err)
				http.Error(w, errCatalog, http.StatusBadGateway)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"count": count, "items": out})
	}
}

// viewingID is the viewing the request names, {viewingId}. One that is no number is
// a viewing nobody has: 404, as for an id that no row of the account has.
func viewingID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "viewingId"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, errViewingUnknown, http.StatusNotFound)
		return 0, false
	}
	return id, true
}

const errViewingUnknown = "no such viewing"

// patchViewing answers PATCH /me/viewings/{viewingId}?tz=: it moves the viewing to
// the day watched_on (16.C31), under the rules of a manual mark (16.C30):
// YYYY-MM-DD in the viewer's zone tz, today or earlier (400
// watched_on_in_future for a later day, watched_on_invalid for a value that is
// no day or a body without it), stored at noon of that day in the zone, or now
// where that noon is still to come. A viewing recorded by playback moves too.
// The title's mark follows its newest viewing. 204; 404 for a viewing the
// account does not have.
func patchViewing(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		id, good := viewingID(w, r)
		if !good {
			return
		}
		loc, good := historyZone(w, r)
		if !good {
			return
		}
		var body struct {
			WatchedOn *string `json:"watched_on"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "body is JSON", http.StatusBadRequest)
			return
		}
		if body.WatchedOn == nil {
			writeJSON(w, http.StatusBadRequest, watchedOnForm)
			return
		}
		at, refused := watchedOnTime(*body.WatchedOn, loc, time.Now())
		if refused != nil {
			writeJSON(w, http.StatusBadRequest, refused)
			return
		}
		if err := st.MoveViewing(r.Context(), userID, id, at); err != nil {
			viewingFailed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteViewing answers DELETE /me/viewings/{viewingId}: it deletes the viewing
// (16.C31). The title's mark follows its newest remaining viewing, and is
// taken off with none left. 204; 404 for a viewing the account does not have.
func deleteViewing(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		id, good := viewingID(w, r)
		if !good {
			return
		}
		if err := st.DeleteViewing(r.Context(), userID, id); err != nil {
			viewingFailed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func viewingFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrViewingNotFound) {
		http.Error(w, errViewingUnknown, http.StatusNotFound)
		return
	}
	storeFailed(w, r, err)
}
