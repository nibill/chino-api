package http

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// seriesEpisodes returns every episode of a series, grouped by season.
// The Series detail page renders each season as an accordion / list. 404
// when katalog-api has no such series, or the viewer's rating cap leaves it
// out; the episodes the cap leaves out are not listed.
func seriesEpisodes(kc, streamKC *katalog.Client, st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		bearer := bearerFrom(r)
		userID, _ := auth.SubjectFromContext(r.Context())
		eps, err := kc.ListSeriesEpisodes(r.Context(), bearer, id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if eps == nil { // katalog-api's 404: no such series, or one the viewer's cap leaves out
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// Stamp the current user's watched_at on each episode so the
		// EpisodesList can render a checkmark next to ones they've
		// finished. stampWatchedSlice no-ops if userID / st is empty.
		stampWatchedSlice(r.Context(), st, userID, eps)
		stampFileDurations(r.Context(), streamKC, bearer, eps)
		// Group by season.
		seasonMap := map[int][]katalog.Item{}
		for _, e := range eps {
			s := 0
			if e.SeasonNumber != nil {
				s = *e.SeasonNumber
			}
			seasonMap[s] = append(seasonMap[s], e)
		}
		var seasons []map[string]any
		nums := make([]int, 0, len(seasonMap))
		for k := range seasonMap {
			nums = append(nums, k)
		}
		sort.Ints(nums)
		for _, n := range nums {
			seasons = append(seasons, map[string]any{
				"season":   n,
				"episodes": seasonMap[n],
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"series_id": id,
			"seasons":   seasons,
			"count":     len(eps),
		})
	}
}

// fileDurationWait is how long a series' episode list waits for the lengths
// of its files of several episodes: a list is not held up by them.
const fileDurationWait = 3 * time.Second

// stampFileDurations sets FileDurationMs on each holder among eps - an
// episode whose file holds others too - to the file's measured length, asked
// of chino-stream once per file, all at once. A length that is not known in
// time stays unset: the client shows the list without it.
func stampFileDurations(ctx context.Context, streamKC *katalog.Client, bearer string, eps []katalog.Item) {
	if streamKC == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, fileDurationWait)
	defer cancel()
	var wg sync.WaitGroup
	for i := range eps {
		if len(eps[i].Covers) == 0 {
			continue
		}
		wg.Add(1)
		go func(e *katalog.Item) {
			defer wg.Done()
			e.FileDurationMs = streamKC.PlayInfoDurationMs(ctx, bearer, e.ID)
		}(&eps[i])
	}
	wg.Wait()
}

// nextEpisode picks the next episode after the one the user is currently
// watching. If `?after={episodeId}` is provided, take the episode after
// that one (per (season,episode) ordering). Otherwise, use the user's
// most recent playback_progress row for any episode of this series; if
// nothing matches, fall back to the first episode, S01E01.
//
// The next episode is after the anchor's file: after the last episode of a
// file that holds several (a double-length finale listed as two), from any
// of them, so an episode the file covers is never the next of the file.
//
// Specials (season 0) are neither the first nor the next episode unless
// the viewer is inside season 0 already: katalog lists them first, so a
// series nobody had started used to begin with a special. 404 when katalog
// has no such series, or the viewer's rating cap leaves it out; an episode
// the cap leaves out is never the next.
func nextEpisode(kc *katalog.Client, st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seriesID := chi.URLParam(r, "id")
		bearer := bearerFrom(r)
		userID, _ := auth.SubjectFromContext(r.Context())

		eps, err := kc.ListSeriesEpisodes(r.Context(), bearer, seriesID)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if eps == nil { // katalog-api's 404: no such series, or one the viewer's cap leaves out
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if len(eps) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"next": nil})
			return
		}

		// Find anchor episode index.
		after := r.URL.Query().Get("after")
		anchorIdx := -1
		if after != "" {
			for i, e := range eps {
				if e.ID == after {
					anchorIdx = i
					break
				}
			}
		}
		if anchorIdx < 0 && st != nil && userID != "" {
			// Take the highest-progress episode of this series the user
			// has touched.
			latest, _ := st.LastWatchedEpisode(r.Context(), userID, episodeIDs(eps))
			if latest != "" {
				for i, e := range eps {
					if e.ID == latest {
						anchorIdx = i
						break
					}
				}
			}
		}

		if anchorIdx < 0 {
			// No anchor: the first episode.
			writeJSON(w, http.StatusOK, map[string]any{"next": eps[firstEpisode(eps)]})
			return
		}
		next := episodeAfter(eps, fileEnd(eps, filesOf(eps), anchorIdx))
		if next < 0 {
			writeJSON(w, http.StatusOK, map[string]any{"next": nil, "reason": "end_of_series"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"next":   eps[next],
			"anchor": eps[anchorIdx].ID,
		})
	}
}

// isSpecial reports whether e is a special: an episode of season 0. One
// without a season number is not.
func isSpecial(e katalog.Item) bool {
	return e.SeasonNumber != nil && *e.SeasonNumber == 0
}

// firstEpisode is the index in eps (non-empty, in (season, episode) order)
// where a viewer who has not started the series begins: its first regular
// episode — specials are extras, not the start. A series of nothing but
// specials begins with the first of them.
func firstEpisode(eps []katalog.Item) int {
	for i, e := range eps {
		if !isSpecial(e) {
			return i
		}
	}
	return 0
}

// episodeAfter is the index of the episode that follows eps[anchor]: the
// next one in order, skipping specials unless the viewer is inside season
// 0 (the anchor is a special). -1 at the end of the series.
func episodeAfter(eps []katalog.Item, anchor int) int {
	inSpecials := isSpecial(eps[anchor])
	for i := anchor + 1; i < len(eps); i++ {
		if inSpecials || !isSpecial(eps[i]) {
			return i
		}
	}
	return -1
}

// files says which of a series' episodes share one file, as katalog-api
// names them (a holder's covers, a covered episode's coveredBy): each
// episode's holder, the episode whose file it plays, by id. An episode with
// a file of its own is not in it, and nothing is for a katalog-api that
// names no covers.
type files map[string]string

func filesOf(eps []katalog.Item) files {
	f := files{}
	for _, e := range eps {
		for _, c := range e.Covers {
			f[c] = e.ID
		}
		if e.CoveredBy != "" {
			f[e.ID] = e.CoveredBy
		}
	}
	return f
}

// holder is the episode whose file the episode id plays: its holder, else
// id itself.
func (f files) holder(id string) string {
	if h, ok := f[id]; ok {
		return h
	}
	return id
}

// fileEnd is the index in eps of the last episode of the file eps[i] plays:
// i, unless the file holds several episodes, then the one of them listed
// last.
func fileEnd(eps []katalog.Item, f files, i int) int {
	end, h := i, f.holder(eps[i].ID)
	for j := i + 1; j < len(eps); j++ {
		if f.holder(eps[j].ID) == h {
			end = j
		}
	}
	return end
}

func episodeIDs(eps []katalog.Item) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.ID
	}
	return out
}

// itemSegments surfaces the analyzer-detected segments for an item so the
// player can render Skip-Intro / Skip-Credits buttons and scrub-bar ticks.
//
// Before responding we clamp each segment's end_ms to the packaged
// content's real duration (from katalog-stream's /play/info, which reads
// the manifest's ffprobe-derived durationMs). TIDB authors segments
// against the TMDB-rounded runtime, which is typically 30-90s longer
// than the actual file; without this pass, credits/intro overlays
// extend past the seek bar and the auto-play-next watcher would never
// fire because the playhead can't reach the stale end_ms. Segments
// that start past the real end are dropped entirely.
//
// If /play/info fails or returns 0 (e.g. item not yet packaged), we
// fall through with the raw segments — same behaviour as before this
// clamp was added. 404 when katalog-api has no such item, or the viewer's
// rating cap leaves it out.
func itemSegments(kc, streamKC *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		segs, err := segmentsOf(r.Context(), kc, streamKC, bearerFrom(r), id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if segs == nil { // katalog-api's 404: no such item, or one the viewer's cap leaves out
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, segmentsAnswer(id, segs))
	}
}

// segmentsOf are the segments of the item id as itemSegments answers them,
// clamped to the packaged content's duration; nil where katalog-api has no
// such item for bearer.
func segmentsOf(ctx context.Context, kc, streamKC *katalog.Client, bearer, id string) ([]katalog.Segment, error) {
	segs, err := kc.ListSegments(ctx, bearer, id)
	if err != nil || segs == nil {
		return segs, err
	}
	if durMs := streamKC.PlayInfoDurationMs(ctx, bearer, id); durMs > 0 {
		clamped := make([]katalog.Segment, 0, len(segs))
		for _, s := range segs {
			if s.StartMs >= durMs {
				continue
			}
			if s.EndMs > durMs {
				s.EndMs = durMs
			}
			clamped = append(clamped, s)
		}
		segs = clamped
	}
	return segs, nil
}

// segmentsAnswer is itemSegments' answer of the segments segs of the item
// id.
func segmentsAnswer(id string, segs []katalog.Segment) map[string]any {
	return map[string]any{
		"item_id":  id,
		"segments": segs,
		"count":    len(segs),
	}
}
