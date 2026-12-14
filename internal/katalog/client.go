// Package katalog is a thin client over the chino read API surface.
// Today this is `katalog-api` (Go, read-only, ADR-011 split — cloud_katalog_ro
// Postgres role); writes from chino-api still go to katalog-manager-api but
// chino-api itself is purely a read consumer, so we never call the write side.
//
// Wire shape: clean REST (`/api/v1/...`), snake_case JSON, paginated envelope
// `{ items, total, limit, offset }`. No OData $filter / $expand magic; query
// parameters are simple (`q`, `year_min`, `year_max`, `rating_min`, `genre`,
// `sort`, `limit`, `offset`). The legacy `/odata/v4/katalog-admin/...` path
// is dead and removed.
package katalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/logline"
)

type Client struct {
	// BaseURL → katalog-api (Go read-only). Owns /api/v1/items, /movies,
	// /series, /episodes, /albums, /genres, /items/{id}, /series/{id}/episodes,
	// /items/{id}/segments, /items/{id}/asset. All snake_case JSON, no OData.
	BaseURL string
	// StreamBaseURL → chino-stream (HLS + trickplay + per-item /play/info).
	// ProxyStream routes /api/play/... here.
	StreamBaseURL string
	// ArtworkBaseURL → katalog-manager-api (CAP Java). Artwork lives in
	// itemartworkdata which is owned by the write surface; katalog-api
	// hasn't grown an artwork endpoint yet. When it does, flip this to
	// match BaseURL and delete the field.
	ArtworkBaseURL string

	// HTTP is for short-lived JSON/metadata calls (GetItem, ListMovies,
	// etc) — capped to 20 s so a misbehaving katalog upstream can't hang
	// the API.
	HTTP *http.Client
	// HTTPStream is used by ProxyStream for /play and /play/subtitles.
	// No total-time Timeout because video transcodes run for the whole
	// movie (potentially hours). Termination happens via
	// context.WithCancel from the inbound r.Context() — client
	// disconnect cancels the upstream call cleanly.
	HTTPStream *http.Client

	// visible keeps katalog-api's answers of what a capped viewer may be
	// served, of the titles sidecar subtitles belong to (ratings.go), of the
	// episodes one file holds (files.go), and of the kind of each title a
	// list holds (kinds.go).
	visible answers

	// kindSlots bounds the requests Kinds has out at katalog-api at once,
	// for every viewer together (kinds.go).
	kindSlots chan struct{}
	kindOnce  sync.Once
	// kindWait and kindAskWait, where set, stand in for the constants of
	// the same names (kinds.go): the tests' catalog is slow for a moment.
	kindWait, kindAskWait time.Duration
	// now, where set, is the time the answers of Kinds are kept by, and
	// kindHook is called each time a call of Kinds has registered its own
	// requests and taken those it waits for (kinds.go): the tests' clock,
	// and the order of their calls.
	now      func() time.Time
	kindHook func()
}

// New wires the read client. Callers that also need streaming +
// artwork must populate the other base URLs afterwards (see main.go).
// Neither of its clients follows a redirect (answerRedirect).
func New(baseURL string) *Client {
	return &Client{
		BaseURL:    baseURL,
		HTTP:       &http.Client{Timeout: 20 * time.Second, CheckRedirect: answerRedirect},
		HTTPStream: &http.Client{Timeout: 0, CheckRedirect: answerRedirect},
	}
}

// answerRedirect is the CheckRedirect of the clients towards the upstreams:
// an upstream's redirect is its answer, and is not followed
// (http.ErrUseLastResponse), so that a request, and the bearer it carries,
// goes to the upstream it was made for alone. A call of the catalog's takes
// a 3xx for a failure, as any status but 2xx; ProxyStream passes it on
// without its Location, a header not of proxyHeaders.
func answerRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Item is the projection chino-web consumes. Mirrors katalog-api's wire
// shape (snake_case) with a couple of chino-api-only fields appended:
//   - PosterURL / BackdropURL are synthesised on the way out so the
//     frontend hits chino-api's artwork proxy (cookie-gated) instead of
//     katalog-api directly.
//   - WatchedAt is filled in by chino-api after a per-user lookup
//     against its own progress table; never comes from katalog-api.
type Item struct {
	ID          string  `json:"id"`
	Type        string  `json:"type,omitempty"`
	Title       string  `json:"title"`
	Year        *int    `json:"year,omitempty"`
	Rating      float64 `json:"rating,omitempty"`
	Description string  `json:"description,omitempty"`
	Tagline     string  `json:"tagline,omitempty"`
	DurationMs  int64   `json:"duration_ms,omitempty"`
	PosterURL   string  `json:"poster_url,omitempty"`
	BackdropURL string  `json:"backdrop_url,omitempty"`

	// Episode coordinates, only set for type=episode.
	SeasonNumber  *int   `json:"season_number,omitempty"`
	EpisodeNumber *int   `json:"episode_number,omitempty"`
	ParentID      string `json:"parent_id,omitempty"`

	// One file that holds several episodes (a double-length finale listed as
	// two), as katalog-api sends it, under its names: the file is the
	// holder's, the first episode it holds, whose Covers are the others in
	// episode order and whose EpisodeEnd is the last episode number the file
	// holds; each of the others has CoveredBy, the holder's id, and plays the
	// holder's package. A client can show the holder as E15–16
	// (EpisodeNumber–EpisodeEnd). Omitted on every other item, and by a
	// katalog-api that knows none of it.
	CoveredBy  string   `json:"coveredBy,omitempty"`
	Covers     []string `json:"covers,omitempty"`
	EpisodeEnd *int     `json:"episodeEnd,omitempty"`

	// FileDurationMs is how long the file a holder plays is, as measured (the
	// package's duration, PlayInfoDurationMs): the one thing to play for the
	// episodes it holds, and its length is not any one episode's DurationMs.
	// Set by chino-api in a series' episode list, on holders alone; omitted
	// where the file's length is not known.
	FileDurationMs int64 `json:"file_duration_ms,omitempty"`

	// MinAge is the age a viewer must be to be served the title (an admin's
	// rating, else an episode's series', else its certification's); nil
	// when nothing rates it, and a pointer so 0 survives the round-trip.
	// Certification and CertificationCountry are the certification the age
	// comes from as TMDB gives it ("12" in "DE", "PG-13" in "US"), empty
	// when an admin rated the title or nothing did. As katalog-api sends
	// them.
	MinAge               *int   `json:"min_age,omitempty"`
	Certification        string `json:"certification,omitempty"`
	CertificationCountry string `json:"certification_country,omitempty"`

	// Optional rich associations populated by GetItemDetail.
	Genres    []string    `json:"genres,omitempty"`
	Cast      []CastEntry `json:"cast,omitempty"`
	Subtitles []Subtitle  `json:"subtitles,omitempty"`
	Trailers  []Trailer   `json:"trailers,omitempty"`
	Extras    []Extra     `json:"extras,omitempty"`
	Segments  *SegSummary `json:"segments,omitempty"`
	// Fonts are the fonts of the package the item plays (katalog-api's
	// fonts, with the subtitles), which the subtitles list offers; the item
	// itself is sent without them.
	Fonts []Font `json:"-"`

	// WatchedAt is set by chino-api (not katalog) when the current user
	// has marked this item watched. Nil means unwatched. Lives on Item
	// because chino-api enriches lists in-place before returning JSON.
	WatchedAt *time.Time `json:"watched_at,omitempty"`

	// Roles is set on a person's filmography only: the person's roles on
	// this item, in katalog-api's credit order.
	Roles []string `json:"roles,omitempty"`

	// Match and Series are set on a search's titles only (Search): how the
	// title matched the query (exact, prefix, words, alternative, similar,
	// plot), and an episode's series, as katalog-api sends them, with the
	// series' poster.
	Match  string        `json:"match,omitempty"`
	Series *SearchSeries `json:"series,omitempty"`
}

// CastEntry is one credit, as katalog-api sends it. Role is an open
// vocabulary (actor, creator, director, writer, producer, composer,
// cinematographer, editor, or any other token); a client shows the roles it
// knows.
type CastEntry struct {
	// PersonID deep-links a cast chip to /people/{id} (filmography).
	PersonID string `json:"person_id,omitempty"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	// Job is the job within the role ("Screenplay"), Character the part an
	// actor plays, Order the billing order within the role (0 first — a
	// pointer, so 0 survives the round-trip) and EpisodeCount how many
	// episodes of a series the credit covers. Each is omitted when unknown.
	Job          string `json:"job,omitempty"`
	Character    string `json:"character,omitempty"`
	Order        *int   `json:"order,omitempty"`
	EpisodeCount *int   `json:"episode_count,omitempty"`
}

type Subtitle struct {
	ID      string `json:"id"`
	Lang    string `json:"lang"`
	Label   string `json:"label,omitempty"`
	Format  string `json:"format,omitempty"`
	Default bool   `json:"default,omitempty"`
	// Forced is a subtitle a player shows by itself for the language it is in
	// (katalog-api's forced, katalog-manager's isforced).
	Forced bool `json:"forced,omitempty"`
	// URL is synthesised by chino-api's subtitles handler, NOT returned
	// by katalog-api. Points at /api/v1/play/subs/<id>.vtt which the
	// chino-api proxy forwards to chino-stream → file on disk.
	URL string `json:"url,omitempty"`
	// StyledFormat is katalog-api's styled_format: the format of the styled
	// original its package keeps beside the subtitle's file (ass, an ASS or
	// an SSA script), for a player that draws styles; "" for a subtitle
	// without one. The subtitle itself stays the file Format names. The
	// subtitles list says it in Styled instead.
	StyledFormat string `json:"styled_format,omitempty"`
	// Styled is set by chino-api's subtitles handler, not katalog-api: the
	// styled original's URL (/api/v1/play/subs/<id>.ass) and format.
	Styled *StyledSubtitle `json:"styled,omitempty"`
}

// StyledSubtitle is a subtitle's styled original as the subtitles list
// offers it: a player that draws styles (libass) loads the script at URL
// with the fonts the list names; every other client plays the subtitle's
// own URL.
type StyledSubtitle struct {
	URL    string `json:"url"`
	Format string `json:"format"`
}

// Font is a font file of the package an item plays, which its styled
// subtitles are drawn with: ID, Format (ttf, otf, ttc, woff, woff2; "" for
// bytes that are none of them) and Names (the names a style or an override
// tag asks for it by) are katalog-api's; URL is set by chino-api's subtitles
// handler (/api/v1/play/fonts/<id>.<format>).
type Font struct {
	ID     string   `json:"id"`
	Format string   `json:"format,omitempty"`
	Names  []string `json:"names"`
	URL    string   `json:"url,omitempty"`
}

// Trailer is one of the item's links to an online video, as katalog-api
// sends it. Installed clients read every entry as such a link: mobile and TV
// decode url as required (an entry without one fails the whole item), and
// every client opens a trailer's url outside the app. So nothing but these
// links goes here; a trailer this server plays is an Extra.
type Trailer struct {
	Site       string `json:"site,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
}

// Extra is one of a movie's or a series' extras that plays: a trailer, a
// teaser, a featurette, … that is a file of its own, packaged for streaming
// apart from the title (katalog-api's include=extras), in the order a viewer
// sees them. ID, Kind (trailer, teaser, featurette, behind-the-scenes,
// making-of, deleted-scene, interview, gag-reel, short, other), Title,
// Language (BCP 47) and DurationMs are katalog-api's; SeasonNumber is set on
// a series' extra of one season (0 the specials).
//
// PlayPath is synthesised by chino-api, as PosterURL is: the extra's HLS
// master, /api/v1/items/{id}/extras/{extraId}/play/master.m3u8, which a
// client asks for as it asks for a title's master (?stream=<token>,
// &caps=). Local is always true: an extra plays from this server, where a
// Trailer is a link to elsewhere.
type Extra struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Language     string `json:"language,omitempty"`
	DurationMs   int64  `json:"duration_ms,omitempty"`
	SeasonNumber *int   `json:"season_number,omitempty"`
	Local        bool   `json:"local"`
	PlayPath     string `json:"play_path"`
}

// extraPlayPath is the path of the HLS master of the extra extraID of the
// title itemID on chino-api.
func extraPlayPath(itemID, extraID string) string {
	return "/api/v1/items/" + url.PathEscape(itemID) + "/extras/" + url.PathEscape(extraID) + "/play/master.m3u8"
}

type SegSummary struct {
	HasIntro   bool `json:"has_intro"`
	HasCredits bool `json:"has_credits"`
	HasRecap   bool `json:"has_recap"`
	Count      int  `json:"count"`
}

// upstreamItem mirrors katalog-api's wire shape verbatim. Kept separate
// from Item so the chino-api-only fields (PosterURL synthesis, WatchedAt
// enrichment) don't accidentally leak into the upstream parser.
type upstreamItem struct {
	ID            string  `json:"id"`
	Type          string  `json:"type"`
	Title         string  `json:"title"`
	SortTitle     string  `json:"sort_title,omitempty"`
	Year          *int    `json:"year"`
	Rating        float64 `json:"rating"`
	Description   string  `json:"description"`
	Tagline       string  `json:"tagline"`
	DurationMs    int64   `json:"duration_ms"`
	SeasonNumber  *int    `json:"season_number"`
	EpisodeNumber *int    `json:"episode_number"`
	ParentID      string  `json:"parent_id"`

	// Set on the episodes of one file that holds several (Item's CoveredBy,
	// Covers and EpisodeEnd); absent on every other item.
	CoveredBy  string   `json:"coveredBy"`
	Covers     []string `json:"covers"`
	EpisodeEnd *int     `json:"episodeEnd"`

	MinAge               *int   `json:"min_age"`
	Certification        string `json:"certification"`
	CertificationCountry string `json:"certification_country"`

	// Populated only by GET /items/{id}?include=…; absent on list responses.
	Genres    []string                `json:"genres,omitempty"`
	Cast      []CastEntry             `json:"cast,omitempty"`
	Subtitles []Subtitle              `json:"subtitles,omitempty"`
	Fonts     []Font                  `json:"fonts,omitempty"`
	Trailers  []Trailer               `json:"trailers,omitempty"`
	Extras    []upstreamExtra         `json:"extras,omitempty"`
	Segments  *upstreamSegmentSummary `json:"segments,omitempty"`

	// Populated only on GET /people/{id}'s filmography.
	Roles []string `json:"roles,omitempty"`
}

// upstreamExtra is one of an item's extras as katalog-api sends it; the list
// is absent when the item has none, and from a katalog-api or a catalog that
// knows no extras yet.
type upstreamExtra struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Language     string `json:"language"`
	DurationMs   int64  `json:"duration_ms"`
	SeasonNumber *int   `json:"season_number"`
}

type upstreamSegmentSummary struct {
	Count      int  `json:"count"`
	HasIntro   bool `json:"has_intro"`
	HasCredits bool `json:"has_credits"`
	HasRecap   bool `json:"has_recap"`
}

func (u upstreamItem) toItem() Item {
	it := Item{
		ID:            u.ID,
		Type:          u.Type,
		Title:         u.Title,
		Year:          u.Year,
		Rating:        u.Rating,
		Description:   u.Description,
		Tagline:       u.Tagline,
		DurationMs:    u.DurationMs,
		SeasonNumber:  u.SeasonNumber,
		EpisodeNumber: u.EpisodeNumber,
		ParentID:      u.ParentID,
		CoveredBy:     u.CoveredBy,
		Covers:        u.Covers,
		EpisodeEnd:    u.EpisodeEnd,
		MinAge:        u.MinAge,
		PosterURL:     "/api/v1/items/" + u.ID + "/poster",
		BackdropURL:   "/api/v1/items/" + u.ID + "/backdrop",
		Genres:        u.Genres,
		Cast:          u.Cast,
		Subtitles:     u.Subtitles,
		Fonts:         u.Fonts,
		Trailers:      u.Trailers,
		Roles:         u.Roles,

		Certification:        u.Certification,
		CertificationCountry: u.CertificationCountry,
	}
	if u.Segments != nil {
		it.Segments = &SegSummary{
			Count:      u.Segments.Count,
			HasIntro:   u.Segments.HasIntro,
			HasCredits: u.Segments.HasCredits,
			HasRecap:   u.Segments.HasRecap,
		}
	}
	// Each extra plays at its play path, built as the poster's URL is.
	for _, e := range u.Extras {
		it.Extras = append(it.Extras, Extra{
			ID:           e.ID,
			Kind:         e.Kind,
			Title:        e.Title,
			Language:     e.Language,
			DurationMs:   e.DurationMs,
			SeasonNumber: e.SeasonNumber,
			Local:        true,
			PlayPath:     extraPlayPath(u.ID, e.ID),
		})
	}
	// The cast passes through as katalog-api orders and caps it: role by
	// role, billing order within a role, at most 20 actors and 10 people
	// of every other role. Trimming it here (it kept the first 8, actors
	// first) dropped every crew credit of a title with eight actors.
	return it
}

// listResult is the envelope every paginated list endpoint returns.
type listResult struct {
	Items  []upstreamItem `json:"items"`
	Total  int            `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
}

// ListMovies / ListSeries / ListAlbums — convenience wrappers around the
// per-type list endpoints. Bearer is forwarded so katalog-api's
// resource-server check accepts the call.
func (c *Client) ListMovies(ctx context.Context, bearer, q string, limit int) ([]Item, error) {
	return c.listByType(ctx, bearer, "movies", q, limit, 0, nil)
}
func (c *Client) ListSeries(ctx context.Context, bearer, q string, limit int) ([]Item, error) {
	return c.listByType(ctx, bearer, "series", q, limit, 0, nil)
}
func (c *Client) ListAlbums(ctx context.Context, bearer, q string, limit int) ([]Item, error) {
	return c.listByType(ctx, bearer, "albums", q, limit, 0, nil)
}

// ListMoviesFiltered / ListSeriesFiltered expose the browse filter bar:
// optional year-range and rating, plus offset paging.
func (c *Client) ListMoviesFiltered(ctx context.Context, bearer, q string, limit, offset int, extra url.Values) ([]Item, error) {
	return c.listByType(ctx, bearer, "movies", q, limit, offset, extra)
}
func (c *Client) ListSeriesFiltered(ctx context.Context, bearer, q string, limit, offset int, extra url.Values) ([]Item, error) {
	return c.listByType(ctx, bearer, "series", q, limit, offset, extra)
}

// ListEpisodesFiltered lists episodes across all series (katalog's flat
// /episodes entity set), newest-first when sort=newest. Used by the Zap
// pool so shows — the bulk of the packaged catalogue — appear in the feed.
func (c *Client) ListEpisodesFiltered(ctx context.Context, bearer, q string, limit, offset int, extra url.Values) ([]Item, error) {
	return c.listByType(ctx, bearer, "episodes", q, limit, offset, extra)
}

// ListAll is the cross-type browse used by chino-web's global search.
func (c *Client) ListAll(ctx context.Context, bearer, q string, limit int) ([]Item, error) {
	return c.listAt(ctx, bearer, "/api/v1/items", q, limit, 0, nil)
}

func (c *Client) listByType(ctx context.Context, bearer, kind, q string, limit, offset int, extra url.Values) ([]Item, error) {
	return c.listAt(ctx, bearer, "/api/v1/"+kind, q, limit, offset, extra)
}

// newRequest is a GET of katalog-api's path with the query q (may be nil)
// for the viewer of ctx: with its bearer, and with its rating cap as
// max_rating (auth.MaxRatingFromContext), so that katalog-api serves a capped
// viewer only what the cap allows. Every catalog request goes through it.
func (c *Client) newRequest(ctx context.Context, path string, q url.Values, bearer string) (*http.Request, error) {
	if age, capped := auth.MaxRatingFromContext(ctx); capped {
		if q == nil {
			q = url.Values{}
		}
		q.Set("max_rating", strconv.Itoa(age))
	}
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req, nil
}

func (c *Client) listAt(ctx context.Context, bearer, path, q string, limit, offset int, extra url.Values) ([]Item, error) {
	raw, err := c.listPage(ctx, bearer, path, q, limit, offset, extra)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(raw.Items))
	for _, u := range raw.Items {
		out = append(out, u.toItem())
	}
	return out, nil
}

// CountAll is how many titles katalog-api's cross-type list holds for the
// viewer of ctx - a capped one's cap as max_rating, as every catalog request
// (newRequest): the total the list reports, or what its first page holds
// where it reports none. 0 is a catalog that shows the viewer nothing.
func (c *Client) CountAll(ctx context.Context, bearer string) (int, error) {
	raw, err := c.listPage(ctx, bearer, "/api/v1/items", "", 1, 0, nil)
	if err != nil {
		return 0, err
	}
	return max(raw.Total, len(raw.Items)), nil
}

// listPage is one page of katalog-api's list at path, as it answers it.
func (c *Client) listPage(ctx context.Context, bearer, path, q string, limit, offset int, extra url.Values) (*listResult, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	v := url.Values{}
	v.Set("limit", strconv.Itoa(limit))
	if offset > 0 {
		v.Set("offset", strconv.Itoa(offset))
	}
	if q != "" {
		v.Set("q", q)
	}
	for k, vals := range extra {
		for _, val := range vals {
			v.Set(k, val)
		}
	}
	req, err := c.newRequest(ctx, path, v, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("katalog %s: %d %s", path, resp.StatusCode, string(body))
	}
	var raw listResult
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode katalog: %w", err)
	}
	return &raw, nil
}

// GetItem returns a single item by id, no associations. 404 → (nil, nil).
func (c *Client) GetItem(ctx context.Context, bearer, id string) (*Item, error) {
	return c.getItem(ctx, bearer, id, "")
}

// GetItemDetail returns the item plus its rich associations
// (genres, cast, subtitles, trailers, extras, segments summary). Single
// REST call — the old four-set OData hop is gone because katalog-api keys
// off the unified items table. A katalog-api that knows no extras ignores
// the token, and the item has none.
func (c *Client) GetItemDetail(ctx context.Context, bearer, id string) (*Item, error) {
	return c.getItem(ctx, bearer, id, "genres,cast,subtitles,trailers,extras,segments")
}

func (c *Client) getItem(ctx context.Context, bearer, id, include string) (*Item, error) {
	var q url.Values
	if include != "" {
		q = url.Values{"include": {include}}
	}
	req, err := c.newRequest(ctx, "/api/v1/items/"+url.PathEscape(id), q, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("katalog item(%s): %d %s", id, resp.StatusCode, string(body))
	}
	var u2 upstreamItem
	if err := json.NewDecoder(resp.Body).Decode(&u2); err != nil {
		return nil, fmt.Errorf("decode katalog: %w", err)
	}
	if u2.ID == "" {
		return nil, nil
	}
	it := u2.toItem()
	return &it, nil
}

// ListGenres returns the catalogue-wide genre list, sorted alphabetically.
// Used by chino-web's browse filter chips so the picker shows real values.
func (c *Client) ListGenres(ctx context.Context, bearer string) ([]string, error) {
	req, err := c.newRequest(ctx, "/api/v1/genres", nil, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog genres: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("katalog genres: %d", resp.StatusCode)
	}
	var raw struct {
		Genres []string `json:"genres"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw.Genres, nil
}

// ListSeriesEpisodes returns every episode under a given series, ordered
// by season+episode. Used to render the Series detail page.
func (c *Client) ListSeriesEpisodes(ctx context.Context, bearer, seriesID string) ([]Item, error) {
	req, err := c.newRequest(ctx, "/api/v1/series/"+url.PathEscape(seriesID)+"/episodes", nil, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog episodes: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("katalog episodes: %d %s", resp.StatusCode, string(body))
	}
	var raw struct {
		Items []upstreamItem `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(raw.Items))
	for _, r := range raw.Items {
		out = append(out, r.toItem())
	}
	return out, nil
}

// ListSimilar returns up to N "more like this" items for the given
// source item, scored upstream by shared genre + cast (see
// katalog-api ListSimilar). Returns nil on a 404 — the source item
// id is unknown — so chino-api callers can degrade to a hidden row
// instead of surfacing an error to the UI.
func (c *Client) ListSimilar(ctx context.Context, bearer, itemID string, limit int) ([]Item, error) {
	if limit <= 0 || limit > 50 {
		limit = 12
	}
	req, err := c.newRequest(ctx, "/api/v1/items/"+url.PathEscape(itemID)+"/similar",
		url.Values{"limit": {strconv.Itoa(limit)}}, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog similar: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("katalog similar: %d %s", resp.StatusCode, string(body))
	}
	var raw struct {
		Items []upstreamItem `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(raw.Items))
	for _, r := range raw.Items {
		out = append(out, r.toItem())
	}
	return out, nil
}

// Segment is the raw row chino-web's player consumes to draw timeline
// markers and wire Skip-Intro / Skip-Credits buttons.
type Segment struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	StartMs    int64   `json:"start_ms"`
	EndMs      int64   `json:"end_ms"`
	Source     string  `json:"source,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
	Label      string  `json:"label,omitempty"`
}

// ListSegments returns the raw segments for an item, ordered by start time.
func (c *Client) ListSegments(ctx context.Context, bearer, itemID string) ([]Segment, error) {
	req, err := c.newRequest(ctx, "/api/v1/items/"+url.PathEscape(itemID)+"/segments", nil, bearer)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("katalog segments: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("katalog segments: %d %s", resp.StatusCode, string(body))
	}
	var raw struct {
		Items []Segment `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw.Items, nil
}

// PlayInfoDurationMs returns the truth content duration (ffprobe-derived
// from the packaged manifest) for an item, by calling chino-stream's
// /api/play/{id}/info. Used to clamp stale TIDB segment end_ms values
// authored against TMDB-rounded runtimes longer than the actual file.
// Returns 0 on any soft failure — callers treat 0 as "skip clamping".
//
// Uses StreamBaseURL, not BaseURL, since /api/play lives on
// chino-stream — separated from katalog-api.
func (c *Client) PlayInfoDurationMs(ctx context.Context, bearer, itemID string) int64 {
	if c.StreamBaseURL == "" {
		return 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.StreamBaseURL+"/api/play/"+url.PathEscape(itemID)+"/info", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return 0
	}
	var raw struct {
		DurationMs int64 `json:"duration_ms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return 0
	}
	return raw.DurationMs
}

// proxyUpstream is an upstream ProxyStream forwards to: its name, for the
// server's log, and the answer of a request it did not answer, or failed
// (500 or more), a fixed line that says what the caller cannot have.
type proxyUpstream struct{ name, answer string }

// proxyHeaders are the headers of an upstream's answer below 400 that
// ProxyStream passes on, what a player or a browser needs of it: what the
// body is and how long (Content-Type, Content-Length, Content-Encoding), the
// ranges of it (Content-Range, Accept-Ranges), how long it may be kept and
// how it is revalidated (Cache-Control, Expires, ETag, Last-Modified, Vary),
// and when to ask again (Retry-After). proxyErrorHeaders are those of an
// error answer (400 or more): Retry-After, when to ask again (a 429, a 503),
// and Content-Range, the length a range has to fall within (a 416). No other
// header of an upstream's goes on, and none of an error answer's body.
var (
	proxyHeaders = []string{"Content-Type", "Content-Length", "Content-Encoding", "Content-Range", "Accept-Ranges",
		"Cache-Control", "Expires", "ETag", "Last-Modified", "Vary", "Retry-After"}
	proxyErrorHeaders = []string{"Retry-After", "Content-Range"}
)

// contentRange is a Content-Range in its own syntax: bytes first-last/length,
// the length * where it is not known, or bytes */length.
var contentRange = regexp.MustCompile(`^bytes (?:[0-9]{1,19}-[0-9]{1,19}/(?:[0-9]{1,19}|\*)|\*/[0-9]{1,19})$`)

// servedTypes are the media types an upstream's answer below 400 goes on
// with: what the routes ProxyStream serves answer, as chino-stream's and
// katalog-manager's handlers set them and the routes' tests have them, each
// with its routes. One that ends in "/" is a family, each of its types but
// one in +xml and an SVG. An answer of any other type, or of none, goes on
// as application/octet-stream.
var servedTypes = []string{
	"video/",                        // segments and init segments (…/seg-N.m4s, …/N.m4s, …/init.mp4), the progressive /play
	"audio/",                        // an audio track's segments and init segments (…/play/audio/…, …/play/aN/…)
	"image/",                        // /poster, /backdrop, /people/{id}/profile, /play/trickplay/sprite-N.jpg
	"font/",                         // /play/fonts/{id}.{ext}
	"application/vnd.apple.mpegurl", // every .m3u8: master.m3u8, index.m3u8, playlist.m3u8, iframes.m3u8
	"application/x-mpegurl",         // the same, by its older name
	"text/vtt",                      // …/seg-N.vtt, /play/subtitles/{n}.vtt, /play/subs/{id}.vtt, /play/trickplay/thumbnails.vtt
	"text/x-ssa",                    // /play/subs/{id}.ass, a subtitle's styled original
	"application/pgs",               // /play/subs/{id}.vtt of a sidecar subtitle in a bitmap format
	"application/x-vobsub",          // the same
	"application/dvb-subtitles",     // the same
	"text/plain",                    // /play/prewarm's 202
	"application/json",              // /play/info, an extra's /play/info, /play/packaged-ids, /play/zap-feed
	"application/octet-stream",      // /play/fonts/{id}.bin, and a file of no type the upstream knows
	"multipart/byteranges",          // an answer of several ranges, on any route that serves a range
}

// servedType is v, an upstream's Content-Type, as it goes on: its media type
// where servedTypes has it, with of its parameters a charset of utf-8 and,
// of multipart/byteranges, its boundary, what reading the body needs; else
// application/octet-stream.
func servedType(v string) string {
	const opaque = "application/octet-stream"
	mt, params, err := mime.ParseMediaType(v)
	if err != nil {
		return opaque
	}
	family, sub, _ := strings.Cut(mt, "/")
	if strings.HasSuffix(sub, "+xml") || family == "image" && strings.HasPrefix(sub, "svg") ||
		!slices.ContainsFunc(servedTypes, func(t string) bool { return t == mt || t == family+"/" }) {
		return opaque
	}
	kept := map[string]string{}
	if strings.EqualFold(params["charset"], "utf-8") {
		kept["charset"] = "utf-8"
	}
	if b := params["boundary"]; b != "" && mt == "multipart/byteranges" {
		kept["boundary"] = b
	}
	if typ := mime.FormatMediaType(mt, kept); typ != "" {
		return typ
	}
	return opaque
}

// passHeaders sets on w each of names that from, an upstream's answer, has in
// its own syntax: Retry-After as seconds or an HTTP date, Content-Range as
// contentRange has it, Content-Type as servedType has it, one of them (one
// sent more than once as application/octet-stream); any other as it is.
func passHeaders(w http.ResponseWriter, from http.Header, names []string) {
	for _, name := range names {
		if name == "Content-Type" {
			switch vs := from.Values(name); len(vs) {
			case 0:
			case 1:
				w.Header().Set(name, servedType(vs[0]))
			default:
				w.Header().Set(name, "application/octet-stream")
			}
			continue
		}
		for _, v := range from.Values(name) {
			switch name {
			case "Retry-After":
				if !retryAfter(v) {
					continue
				}
			case "Content-Range":
				if !contentRange.MatchString(v) {
					continue
				}
			}
			w.Header().Add(name, v)
		}
	}
}

// bodied reports whether an answer of status carries a body: every one
// below 400 but 204 No Content and 304 Not Modified (1xx is not passed on).
func bodied(status int) bool {
	return status != http.StatusNoContent && status != http.StatusNotModified
}

// retryAfter reports whether v is a Retry-After in its own syntax: a number
// of seconds, or an HTTP date.
func retryAfter(v string) bool {
	if v != "" && len(v) <= 10 && strings.Trim(v, "0123456789") == "" {
		return true
	}
	_, err := http.ParseTime(v)
	return err == nil
}

var (
	proxyCatalog = proxyUpstream{"katalog-api", "catalog unavailable"}
	proxyStream  = proxyUpstream{"chino-stream", "playback unavailable"}
	proxyArtwork = proxyUpstream{"katalog-manager", "artwork unavailable"}
)

// streamPassKey is the context key of the stream pass a request goes
// upstream with (WithStreamPass).
type streamPassKey struct{}

// WithStreamPass is ctx for a request ProxyStream sends upstream with the
// stream pass pass as its credential, in "Authorization: Stream <pass>" (the
// header chino-stream takes a pass in), in place of any bearer: a cast
// session's media request, which has no bearer of its own.
func WithStreamPass(ctx context.Context, pass string) context.Context {
	return context.WithValue(ctx, streamPassKey{}, pass)
}

// streamScheme is the scheme of the Authorization header a stream pass
// travels in.
const streamScheme = "Stream "

// ProxyStream forwards the named upstream path to the appropriate
// service, copying Range + If-None-Match + query string, with the bearer
// as "Authorization: Bearer" or, for a request of WithStreamPass, its pass
// as "Authorization: Stream" (and no bearer), and streaming a response
// below 400: its status and body, and of its headers proxyHeaders.
// Routing is by path prefix because chino-api stitches three upstreams
// behind one client today:
//
//	/api/play/...    → StreamBaseURL  (chino-stream)
//	/api/artwork/... → ArtworkBaseURL (katalog-manager-api)
//	anything else    → BaseURL        (katalog-api read surface)
//
// When katalog-api grows an artwork endpoint, set ArtworkBaseURL to
// the same value as BaseURL and ProxyStream picks the new home
// automatically.
//
// An upstream that does not answer is 502 with a fixed line, what the caller
// cannot have (proxyUpstream), an upstream's error answer is answered by
// refused, and one it breaks off is that 502 where none of it has gone out
// yet, and cuts the caller's off where bytes of it have; what failed is
// logged on the server, a viewer who went not. A redirect goes on as its
// status, without its Location: HTTPStream does not follow it.
func (c *Client) ProxyStream(w http.ResponseWriter, r *http.Request, upstreamPath, bearer string) {
	base, upstream := c.BaseURL, proxyCatalog
	switch {
	case strings.HasPrefix(upstreamPath, "/api/play"):
		upstream = proxyStream
		if c.StreamBaseURL != "" {
			base = c.StreamBaseURL
		}
	case strings.HasPrefix(upstreamPath, "/api/artwork"):
		upstream = proxyArtwork
		if c.ArtworkBaseURL != "" {
			base = c.ArtworkBaseURL
		}
	}
	u := base + upstreamPath
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	// Forward the original HTTP method so POST endpoints (e.g. the
	// Zap pre-warm fire) flow through. Body is intentionally left
	// nil — the proxied play endpoints don't accept a body today;
	// when one does, this needs r.Body wired in with an io.LimitReader
	// to bound memory.
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u, nil)
	if err != nil {
		http.Error(w, "bad upstream url", http.StatusInternalServerError)
		return
	}
	if pass, _ := r.Context().Value(streamPassKey{}).(string); pass != "" {
		req.Header.Set("Authorization", streamScheme+pass)
	} else if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// Range for byte ranges; If-None-Match so a client revalidating what it
	// cached (an artwork ETag) gets the upstream's 304, not the bytes again.
	for _, h := range []string{"Range", "If-None-Match"} {
		for _, v := range r.Header.Values(h) {
			req.Header.Add(h, v)
		}
	}
	resp, err := c.HTTPStream.Do(req)
	if err != nil {
		// The error names the upstream's URL: through logline.Quote. A viewer
		// who went before the upstream answered is logged as such, once.
		if errors.Is(r.Context().Err(), context.Canceled) {
			log.Printf("chino-api: %s %s: the viewer went before %s answered", r.Method, logline.Route(r), upstream.name)
		} else {
			log.Printf("chino-api: %s %s: %s did not answer: %s", r.Method, logline.Route(r), upstream.name, logline.Quote(err.Error()))
		}
		http.Error(w, upstream.answer, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		refused(w, r, upstream, resp)
		return
	}
	// Nothing goes out before the upstream's first bytes are in: an answer it
	// breaks off before them is 502 with upstream's line, and none of its
	// headers.
	body := &upstreamBody{r: resp.Body}
	first := make([]byte, 4<<10)
	n, _ := io.ReadAtLeast(body, first, 1)
	if n == 0 && body.err != nil {
		brokeOff(r, upstream, body)
		http.Error(w, upstream.answer, http.StatusBadGateway)
		return
	}
	// proxyHeaders alone, a body of no type as application/octet-stream, and
	// a body taken for nothing but its type: which origins may read an answer
	// is chino-api's to say, on its own routes.
	passHeaders(w, resp.Header, proxyHeaders)
	if w.Header().Get("Content-Type") == "" && bodied(resp.StatusCode) {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)
	if n > 0 {
		_, _ = w.Write(first[:n])
	}
	_, _ = io.Copy(w, body)
	if body.err != nil && brokeOff(r, upstream, body) {
		// Bytes of it are out: the caller's answer is cut off
		// (http.ErrAbortHandler), so that it is not taken for the whole.
		panic(http.ErrAbortHandler)
	}
}

// brokeOff logs that upstream broke off its answer to r, body, and reports
// true; where r's viewer went, which broke it off, it logs nothing and
// reports false.
func brokeOff(r *http.Request, upstream proxyUpstream, body *upstreamBody) bool {
	if errors.Is(r.Context().Err(), context.Canceled) {
		return false
	}
	log.Printf("chino-api: %s %s: %s broke off its answer after %d bytes: %s",
		r.Method, logline.Route(r), upstream.name, body.n, logline.Quote(body.err.Error()))
	return true
}

// upstreamBody is an upstream's body as ProxyStream copies it: how much of
// it was read, and the error it broke off with, if any (io.EOF is its end).
type upstreamBody struct {
	r   io.Reader
	n   int64
	err error
}

func (b *upstreamBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// refused answers r with resp, an error answer of upstream (400 or more): its
// status, with a fixed line of chino-api's own as plain text, upstream's for
// 500 or more and the status's words (http.StatusText) for one below, and of
// its headers proxyErrorHeaders alone, in their own syntax. Of an answer of
// 500 or more the first bytes are logged on the server, through
// logline.Quote, but for a 503 with a Retry-After, the upstream busy and
// saying when to ask again, which a player does; one below 500 (a missing
// portrait, a stream token run out) is the caller's to act on, and is not
// logged.
func refused(w http.ResponseWriter, r *http.Request, upstream proxyUpstream, resp *http.Response) {
	line := http.StatusText(resp.StatusCode)
	if resp.StatusCode >= http.StatusInternalServerError || line == "" {
		line = upstream.answer
	}
	passHeaders(w, resp.Header, proxyErrorHeaders)
	busy := resp.StatusCode == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != ""
	if resp.StatusCode >= http.StatusInternalServerError && !busy {
		first, _ := io.ReadAll(io.LimitReader(resp.Body, logline.Max))
		log.Printf("chino-api: %s %s: %s answered %d: %s", r.Method, logline.Route(r), upstream.name, resp.StatusCode, logline.Quote(string(first)))
	}
	http.Error(w, line, resp.StatusCode)
}
