package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// watchedBody is a watched mark's optional body. PlayedMsAgo: how long
// before this request the title was finished, in milliseconds - a mark a
// phone kept while it had no connection, sent as its age so that the
// phone's clock does not matter: the title is watched then, or later where
// it was watched again since. Without it - or without a body, as the
// players and the web send it - the mark is now's.
//
// WatchedOn (16.C30): a mark set by hand for the day the title was watched,
// YYYY-MM-DD in the viewer's time zone (the tz query parameter, as the
// viewings routes have it): today or earlier. The viewing is at noon of that
// day in the zone. It is not sent with played_ms_ago, which says the same
// thing another way.
type watchedBody struct {
	PlayedMsAgo *int64  `json:"played_ms_ago,omitempty"`
	WatchedOn   *string `json:"watched_on,omitempty"`
}

var (
	watchedOnBoth = codeAnswer{Error: "watched_on_invalid",
		Detail: "watched_on and played_ms_ago are not sent together"}
	watchedOnForm = codeAnswer{Error: "watched_on_invalid",
		Detail: "watched_on is a day, YYYY-MM-DD"}
	watchedOnFuture = codeAnswer{Error: "watched_on_in_future",
		Detail: "watched_on is today or earlier in the viewer's time zone"}
)

// watchedOnTime is the time a mark for the day on is recorded at: noon of
// that day in loc. It is a refusal (400) for a day that is not YYYY-MM-DD
// or is a real day neither, and for one after today in loc.
func watchedOnTime(on string, loc *time.Location, now time.Time) (time.Time, *codeAnswer) {
	day, err := time.ParseInLocation("2006-01-02", on, loc)
	if err != nil || day.Format("2006-01-02") != on {
		return time.Time{}, &watchedOnForm
	}
	if on > now.In(loc).Format("2006-01-02") {
		return time.Time{}, &watchedOnFuture
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, loc), nil
}

// postWatched marks an item as fully watched for the current user.
// Called by the player when the user enters the credits segment OR the
// position crosses 95 % of duration (whichever fires first), and by the
// chino-web watched toggle on DetailPage / EpisodesList. The resulting
// watched_history row drives the "Watched" pill on MediaCard and lets
// continue-watching substitute the next episode for finished rows. One
// play of a file that holds several episodes watches each of them: the
// row is written for every episode of the file the item plays (fileOf).
// A mark sent with its age (played_ms_ago) is watched at now() minus it,
// never over a later watch (store.MarkWatchedPlayed). One with a day
// (watched_on, 16.C30) is a viewing at noon of that day, never moving the
// mark back (store.MarkWatchedOn).
//
// Idempotent: re-watching just bumps watched_at.
func postWatched(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		itemID := chi.URLParam(r, "id")
		if itemID == "" {
			http.Error(w, "missing item id", http.StatusBadRequest)
			return
		}
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		var body watchedBody
		if r.Body != nil {
			defer r.Body.Close()
			if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		var on time.Time
		if body.WatchedOn != nil {
			if body.PlayedMsAgo != nil {
				writeJSON(w, http.StatusBadRequest, watchedOnBoth)
				return
			}
			loc, ok := historyZone(w, r)
			if !ok {
				return
			}
			var refused *codeAnswer
			if on, refused = watchedOnTime(*body.WatchedOn, loc, time.Now()); refused != nil {
				writeJSON(w, http.StatusBadRequest, refused)
				return
			}
		}
		ids := fileOf(r, st, kc, userID, itemID)
		var err error
		if body.WatchedOn != nil {
			err = st.MarkWatchedOn(r.Context(), userID, on, ids...)
		} else if body.PlayedMsAgo == nil {
			err = st.MarkWatched(r.Context(), userID, ids...)
		} else {
			// An age below zero (a clock set back since) is now's.
			err = st.MarkWatchedPlayed(r.Context(), userID, time.Duration(max(*body.PlayedMsAgo, 0))*time.Millisecond, ids...)
		}
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// listWatched returns the current user's watch history newest-first,
// each entry resolved against katalog so the client can render a
// MediaCard without a follow-up fetch. Mirrors the parallel-resolve
// pattern continueWatching uses (worker pool with cap=6, in-place
// compaction). Paginated via ?limit + ?offset for heavy watchers.
type watchedItem struct {
	katalog.Item
	WatchedAt string `json:"watched_at"`
}

func listWatched(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		bearer := bearerFrom(r)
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
		rows, err := st.ListWatched(r.Context(), userID, limit, offset)
		if err != nil {
			storeFailed(w, r, err)
			return
		}

		out := make([]watchedItem, len(rows))
		ok := make([]bool, len(rows))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 6)
		for i, row := range rows {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, row store.WatchedRow) {
				defer wg.Done()
				defer func() { <-sem }()
				item, err := kc.GetItem(r.Context(), bearer, row.ItemID)
				if err != nil || item == nil {
					return
				}
				out[i] = watchedItem{Item: *item, WatchedAt: row.WatchedAt.Format("2006-01-02T15:04:05Z07:00")}
				ok[i] = true
			}(i, row)
		}
		wg.Wait()

		// Compact in-place, preserving the newest-first order.
		compact := out[:0]
		for i, valid := range ok {
			if valid {
				compact = append(compact, out[i])
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": compact})
	}
}

// deleteWatched clears the watched_history row for an item. Counterpart
// to postWatched — used by the chino-web toggle so the user can unmark
// something they accidentally finished or want to re-watch fresh. As
// postWatched, for every episode of the file the item plays.
func deleteWatched(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		itemID := chi.URLParam(r, "id")
		if itemID == "" {
			http.Error(w, "missing item id", http.StatusBadRequest)
			return
		}
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if err := st.UnmarkWatched(r.Context(), userID, fileOf(r, st, kc, userID, itemID)...); err != nil {
			storeFailed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
