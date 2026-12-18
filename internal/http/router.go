package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/config"
	"github.com/zaentrum/chino-api/internal/eventsse"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/logline"
	"github.com/zaentrum/chino-api/internal/metrics"
	"github.com/zaentrum/chino-api/internal/portal"
	"github.com/zaentrum/chino-api/internal/store"
)

func NewRouter(cfg config.Config, st *store.Store, events *eventsse.Broker) (http.Handler, error) {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	// middleware.Logger, with ?token= / ?stream= values blanked out.
	r.Use(requestLogger(os.Stdout))
	r.Use(middleware.Recoverer)
	r.Use(metrics.Middleware)
	// NB: middleware.Timeout is NOT applied at the top level — it would
	// kill long-lived /play transcodes mid-stream. Applied per-group
	// below so non-streaming routes still get a sane safety cap.

	r.Get("/api/healthz", func(w http.ResponseWriter, _ *http.Request) {
		// The same for every caller and holding nothing secret, as /api/config:
		// an app in a page of another origin reads it before it asks for that.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "product": "chino"})
	})

	r.Get("/api/openapi.yaml", serveOpenAPI)

	// Unauthenticated, CORS-open discovery doc so a neutral self-host
	// client that knows only the server URL can learn the OIDC issuer +
	// public client ids and bootstrap sign-in. See appconfig.go. Its
	// features.watchlist_kinds holds with a database and sign-in on, where
	// the account keeps its settings.
	r.Get("/api/config", appConfig(cfg, st != nil))

	// Prometheus scrape target — un-authed because the chino-api Service
	// is cluster-internal; only the in-cluster hyperv-prometheus reaches
	// it (and chino-beta's network policy gates ingress).
	r.Method("GET", "/metrics", metrics.Handler())

	signer, err := auth.NewSigner(cfg.StreamSigningKey)
	if err != nil {
		return nil, err
	}
	verifier := auth.NewVerifier(cfg.OIDCIssuer, cfg.OIDCAudience, cfg.OIDCEnabled).WithStreamSigner(signer)
	kc := katalog.New(cfg.KatalogBaseURL)
	kc.StreamBaseURL = cfg.StreamBaseURL
	kc.ArtworkBaseURL = cfg.ArtworkBaseURL
	// streamKC keeps the same shape but its BaseURL points directly at
	// chino-stream so /api/play/* proxy calls don't have to re-route
	// through ProxyStream's path-prefix check. PlayInfoDurationMs reads
	// StreamBaseURL off the client struct so a single field is plenty.
	streamKC := katalog.New(cfg.StreamBaseURL)
	streamKC.StreamBaseURL = cfg.StreamBaseURL
	// Portal client for addon UI-extension slots (best-effort; empty when the
	// portal is unset/unreachable, so a no-addon instance shows no extra UI).
	pc := portal.New(cfg.PortalBaseURL)
	// The tracker of the bug-report pipeline, OpenProject or GitLab
	// (16.C26). Nil when reports can't be filed — postFeedback answers 503
	// and the clients treat the feature as off; a Secret that names a
	// tracker they can't be filed into is logged once, here, by its keys'
	// names.
	var tr tracker
	if on, why := feedbackSetting(cfg); on { // what /api/config reports as features.feedback
		tr = newTracker(cfg)
	} else if why != "" {
		slog.Warn("chino-api: bug reports are off: " + why)
	}

	// Every route of one title holds a capped viewer to its cap: a title the
	// cap does not allow is 404 there, as one there is not (ratings.go).
	g := gate{kc: kc}
	title, item := g.title("id"), g.title("itemId")

	r.Route("/api/v1", func(r chi.Router) {
		// Default group: OIDC bearer (header or the deprecated ?token=).
		// Stream tokens are NOT accepted here — they're scoped to the
		// media routes, /events and /play/events, so a leaked stream
		// token can't be exchanged for /me/watched or /items/*
		// mutations. 2-minute timeout cap keeps non-stream routes from
		// hanging on katalog upstreams.
		r.Group(func(r chi.Router) {
			r.Use(middleware.Timeout(2 * time.Minute))
			r.Use(verifier.Middleware)
			// Who the person is, their rights and whether they have a
			// code (me.go).
			r.Get("/me", getMe(st))
			// The signed-in person deletes their account: what chino keeps
			// of them here, then the account through portal-api (account.go).
			r.Delete("/me", deleteMe(st, pc, cfg.AccountDeletionToken))
			// The settings the account keeps, the same on every device it
			// signs in on (settings.go).
			r.Get("/me/settings", getSettings(st))
			r.Patch("/me/settings", patchSettings(st))
			// The account lock: the person's own code, set, changed or
			// removed, and checked for an app before the account opens on a
			// device several accounts share (lock.go). With the bearer in the
			// header alone, as the admin's routes of it below.
			r.With(bearerInHeader).Put("/me/lock", putLock(st))
			r.With(bearerInHeader).Post("/me/lock/check", postLockCheck(st))
			r.Get("/me/continue-watching", continueWatching(st, kc))
			// Mints a long-lived stream token (TTL 6 h) the player
			// uses on <video src> URLs so OIDC silent-renew can't
			// kill the in-flight ffmpeg transcode by rotating the URL.
			r.Post("/me/stream-token", postStreamToken(signer, st))
			// A cast pass for one title, which the phone hands the TV app
			// it casts to: good once and for 60 seconds, traded there for
			// a session of the person's for that title alone (cast.go),
			// whose id is of the catalog's shape (castItemShape), asked
			// before the title gate asks the catalog.
			r.With(castItemShape, title).Post("/me/items/{id}/cast-pass", postCastPass(st, kc, streamKC, signer))
			// The phone stops casting: every cast session of the person's
			// ends, or those of one title (?item=), and so does a pass not
			// traded yet (cast.go).
			r.Delete("/me/cast-sessions", deleteCastSessions(st))
			// Which of the titles a client keeps the viewer may watch now,
			// in one request: the phone deletes the downloads of the others
			// (available.go).
			r.Post("/me/available", postAvailable(g, kc))
			r.Get("/items", listItems(st, kc))
			// One search of the catalog: films, series and episodes ranked
			// together by how they match the query, and the people apart
			// (search.go).
			r.Get("/search", search(st, kc))
			r.With(title).Get("/items/{id}", itemDetail(st, kc))
			// Watched, and the progress below, are a file's: a write for an
			// episode of a file that holds several goes to each (files.go).
			r.With(title).Post("/me/items/{id}/watched", postWatched(st, kc))
			r.With(title).Delete("/me/items/{id}/watched", deleteWatched(st, kc))
			r.Get("/me/watched", listWatched(st, kc))
			// The watch history by month and a month's viewings (16.C29).
			r.Get("/me/viewings/months", listViewingMonths(st, kc))
			r.Get("/me/viewings", listViewings(st, kc))
			// A viewing moved to another day or deleted (16.C31).
			r.Patch("/me/viewings/{viewingId}", patchViewing(st))
			r.Delete("/me/viewings/{viewingId}", deleteViewing(st))
			r.With(title).Get("/items/{id}/segments", itemSegments(kc, streamKC))
			r.With(title).Get("/items/{id}/similar", similarItems(st, kc))
			// People search + filmography (search an actor → see their
			// films). Proxies katalog-api; the filmography items get the
			// same poster + watched_at enrichment as the browse lists.
			r.Get("/people", searchPeople(kc))
			r.Get("/people/{id}", getPerson(st, kc))
			r.With(title).Get("/series/{id}/episodes", seriesEpisodes(kc, streamKC, st))
			r.With(title).Get("/series/{id}/next-episode", nextEpisode(kc, st))
			r.Get("/genres", listGenres(kc))
			r.With(title).Get("/items/{id}/subtitles", subtitlesList(kc))
			// The instance's subtitle languages, asked of katalog-manager
			// with the viewer's bearer and kept for every viewer
			// (subtitle_languages.go).
			r.Get("/subtitles/languages", newSubtitleLanguages(cfg.KatalogManagerURL).ServeHTTP)

			// Addon UI-extension slots: the SPA asks for the contributions
			// for a named slot (e.g. search.empty) and renders them natively.
			// Empty for a no-addon instance.
			r.Get("/extensions", listExtensions(pc))

			// Notices addons left the signed-in person, kept by portal-api
			// and forwarded with their bearer — best effort, like the slots:
			// the list is empty, with available false, when portal-api does
			// not answer (notices.go).
			r.Get("/notices", listNotices(pc))
			r.Post("/notices/read-all", readAllNotices(pc))
			r.Post("/notices/{noticeId}/read", readNotice(pc))
			r.Delete("/notices/{noticeId}", deleteNotice(pc))

			// User-state endpoints (chino-api owns these, not katalog-stream).
			// Resume position: GET returns the last saved second; POST writes
			// it. The player calls POST every ~10s while watching and GET
			// once on mount to decide whether to offer "Resume from X:YZ?".
			r.With(title).Get("/items/{id}/progress", getProgress(st))
			r.With(title).Post("/items/{id}/progress", postProgress(st, kc))

			// Named watchlists — the user can keep several lists, each a
			// grid of items, with exactly one default named "Watchlist".
			// The picker on the detail page toggles item membership per
			// list; memberships hydrates the checkmarks + card "saved"
			// badge in one round-trip. (memberships is registered before
			// the {listId} routes so chi matches the static segment.) A
			// list is answered by kind (?kind=movie, ?kind=series) and the
			// overview with its counts by kind (?include=counts), the kinds
			// asked of katalog-api.
			r.Get("/me/watchlists", listWatchlists(st, g, kc))
			r.Post("/me/watchlists", createWatchlist(st))
			r.Get("/me/watchlists/memberships", watchlistMemberships(st, g))
			r.Get("/me/watchlists/{listId}", getWatchlist(st, g, kc))
			r.Patch("/me/watchlists/{listId}", renameWatchlist(st))
			r.Delete("/me/watchlists/{listId}", deleteWatchlist(st))
			r.With(item).Put("/me/watchlists/{listId}/items/{itemId}", setWatchlistItem(st, true))
			r.With(item).Delete("/me/watchlists/{listId}/items/{itemId}", setWatchlistItem(st, false))

			// Back-compat watchlist routes — UNCHANGED response shapes for
			// already-installed mobile/TV builds, but now backed by the
			// user's default list (resolved/created via EnsureDefaultList)
			// instead of the legacy single watchlist flag table.
			r.Get("/me/watchlist", defaultListGet(st, g))
			r.With(title).Put("/me/watchlist/{id}", defaultListSet(st, true))
			r.With(title).Delete("/me/watchlist/{id}", defaultListSet(st, false))

			// Likes stay on the simple per-user flag table — unchanged.
			likesSpec := flagSpec{table: store.LikesTable, field: "liked"}
			r.Get("/me/likes", flagList(st, likesSpec, g))
			r.With(title).Put("/me/likes/{id}", flagSet(st, likesSpec, true))
			r.With(title).Delete("/me/likes/{id}", flagSet(st, likesSpec, false))

			// Bug-report intake. Multipart (report JSON + optional
			// screenshot) → an OpenProject Bug work package or a
			// GitLab issue (tracker.go), with
			// fingerprint dedup + per-user rate limiting. Clients
			// silently drop auto reports on any non-2xx; manual
			// reports surface errors in the dialog.
			r.Post("/feedback", postFeedback(st, tr))

			// Admin: an item's packaging, and its steps to watch it by,
			// forwarded to katalog-manager (the catalog's writer, not the
			// read-only katalog-api) with the admin's bearer
			// (admin_package.go). For a bearer with the admin role; the
			// check is in the handlers, so the rest of the chain needs no
			// role-aware auth.
			admin := newAdminAccess(cfg.AdminRole, cfg.AdminSubjects)
			r.With(title).Post("/admin/items/{id}/package", postPackageRequest(admin, cfg.KatalogManagerURL))
			r.With(title).Get("/admin/items/{id}/package", getPackageStatus(admin, cfg.KatalogManagerURL))
			// Admin: what chino keeps of an account an admin deletes on the
			// portal's People page, for portal-api with the account deletion
			// token (account.go).
			r.Delete("/admin/accounts/{sub}/data", deleteAccountData(st, admin, cfg.AccountDeletionToken))
			// The same deletion, forgotten where portal-api then fails to
			// delete the account itself: the person writes again at once.
			r.Delete("/admin/accounts/{sub}/deleted", forgetDeletion(st, admin, cfg.AccountDeletionToken))
			// Admin: whether an account has a code, and clearing it for a
			// person who forgot it (lock.go).
			r.With(bearerInHeader).Get("/admin/accounts/{sub}/lock", getAccountLock(st, admin))
			r.With(bearerInHeader).Delete("/admin/accounts/{sub}/lock", deleteAccountLock(st, admin))
		})

		// A cast session's routes, under /cast (cast.go): the trade of a
		// cast pass, and what the session opens of its title, with its
		// credential in "Authorization: Cast <session>". No bearer and no
		// stream token opens them, and the session opens nothing else.
		castRoutes(r, st, kc, streamKC, signer, g)

		// Live catalog stream (SSE), in its OWN group — the default
		// group's 2-minute timeout would sever long-lived streams (the
		// server's WriteTimeout is already 0 for exactly this reason).
		// Bearer or stream token: an EventSource cannot set a header,
		// and a ?stream= URL survives silent renews where a ?token= one
		// changes (and reconnects) with every renewal. The events are
		// thin catalog notifications, nothing of the user's.
		r.Group(func(r chi.Router) {
			r.Use(verifier.StreamMiddleware)
			r.Get("/events", events.Handler)
		})

		// Telemetry sink. The player batches events (play / pause / seek
		// / waiting / stalled / error / quality switch / network rate)
		// and POSTs them every ~30 s + on `pagehide`. Server logs each
		// event as a structured JSON line for the cluster aggregator.
		// Bearer or stream token: the pagehide flush goes out with
		// navigator.sendBeacon, which cannot set a header either, and the
		// sink only logs and counts — no user state to protect.
		r.Group(func(r chi.Router) {
			r.Use(middleware.Timeout(2 * time.Minute))
			r.Use(verifier.StreamMiddleware)
			r.Post("/play/events", postTelemetry)
		})

		// Play + media-asset group: stream token accepted alongside the
		// bearer. The stream token is the one credential that survives
		// an OIDC silent-renew without changing the URL — also used on
		// poster / backdrop <img src> URLs so the browser doesn't
		// reload every image on every renewal. Open to web players on
		// other origins, a Cast receiver among them (cors.go).
		r.Group(func(r chi.Router) {
			r.Use(mediaCORS)
			r.Use(verifier.StreamMiddleware)
			r = corsGroup{r}
			// Artwork: served from the stream group so <img src=...>
			// URLs stay stable across silent renews. With the OIDC
			// token in the URL, every renewal rotated the URL and the
			// browser fetched every poster + backdrop again — noisy
			// flicker on the home grid every 5 minutes.
			r.With(title).Get("/items/{id}/poster", proxyArtwork(kc, "poster"))
			r.With(title).Get("/items/{id}/backdrop", proxyArtwork(kc, "backdrop"))
			// A person's portrait — what a person's profile_url points at.
			r.Get("/people/{id}/profile", proxyPersonProfile(kc))
			// Legacy progressive-MP4 stream — kept for fallback and for
			// /info codec/probe discovery. The HLS endpoints below are
			// what chino-web uses for playback now.
			r.With(title).Get("/items/{id}/play", proxyPlay(streamKC))
			r.With(title).Get("/items/{id}/play/info", proxyPlayInfo(streamKC))
			// HLS pipeline: master playlist, per-quality media playlist,
			// init segment, on-demand media segments. The proxy
			// preserves query strings (?stream=...) so the same stream
			// token authorises every segment request without rewriting
			// URLs on each level.
			r.With(title).Get("/items/{id}/play/master.m3u8", proxyHLS(streamKC, "master.m3u8"))
			// Zap pager fires this for distance=1 cards. chino-stream
			// returns 202 immediately and warms window 0 in a
			// background goroutine off a dedicated ffmpeg pool.
			r.With(title).Post("/items/{id}/play/prewarm", proxyHLS(streamKC, "prewarm"))
			// Listing of items that already have a finished CMAF
			// package on disk. Used by the Zap pager to filter its
			// candidate pool to instant-start items (packaged items
			// skip ffmpeg, serve in <50ms). Proxies straight through
			// to chino-stream which owns the on-disk truth; a capped
			// viewer's leaves out what its cap does not allow.
			r.Get("/play/packaged-ids", proxyPackagedIDs(streamKC, g))
			// Zap warm-pool feed. chino-stream maintains a small
			// in-RAM pool of speculatively pre-warmed candidates;
			// chino-web's useZapFeed consumes the head of the pool
			// instead of building a cold candidate set per session. A
			// capped viewer's leaves out the cards its cap does not
			// allow.
			r.Get("/play/zap-feed", proxyZapFeed(streamKC, g))
			r.With(title).Get("/items/{id}/play/{quality}/index.m3u8", proxyHLSQ(streamKC, itemUpstream, "index.m3u8"))
			r.With(title).Get("/items/{id}/play/{quality}/init.mp4", proxyHLSQ(streamKC, itemUpstream, "init.mp4"))
			r.With(title).Get("/items/{id}/play/{quality}/{seg:[0-9]+}.m4s", proxyHLSSegment(streamKC, itemUpstream))
			// Audio rendition group (multi-language audio).
			r.With(title).Get("/items/{id}/play/audio/{audioIdx:[0-9]+}/index.m3u8", proxyHLSAudio(streamKC, itemUpstream, "index.m3u8"))
			r.With(title).Get("/items/{id}/play/audio/{audioIdx:[0-9]+}/init.mp4", proxyHLSAudio(streamKC, itemUpstream, "init.mp4"))
			r.With(title).Get("/items/{id}/play/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s", proxyHLSAudioSegment(streamKC, itemUpstream))
			// Packaged-CMAF rendition routes. Rend IDs are v0/v1/.../
			// a0/a1/... — strict regex stops collisions with the
			// legacy {quality} routes above. The master playlist
			// served by katalog-stream points the player at these
			// when the item has been operator-packaged.
			r.With(title).Get("/items/{id}/play/{rendId:[va][0-9]+}/playlist.m3u8", proxyPackagedRendition(streamKC, "playlist.m3u8"))
			r.With(title).Get("/items/{id}/play/{rendId:[va][0-9]+}/iframes.m3u8", proxyPackagedRendition(streamKC, "iframes.m3u8"))
			r.With(title).Get("/items/{id}/play/{rendId:[va][0-9]+}/init.mp4", proxyPackagedRendition(streamKC, "init.mp4"))
			r.With(title).Get("/items/{id}/play/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s", proxyPackagedSegment(streamKC))
			// Packaged WebVTT subtitle renditions (sN): the media playlist
			// and its seg-NNNNN.vtt segments, what a master's
			// TYPE=SUBTITLES group points at (the packager's
			// HLS_SUBTITLES).
			r.With(title).Get("/items/{id}/play/{rendId:s[0-9]+}/playlist.m3u8", proxyPackagedRendition(streamKC, "playlist.m3u8"))
			r.With(title).Get("/items/{id}/play/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt", proxyPackagedSubtitleSegment(streamKC))
			// Trickplay scrub-preview thumbnails. VTT + JPG sprite
			// sheets; the player loads these into hls.js's trickplay
			// hook (or directly via the seek-bar hover UI).
			r.With(title).Get("/items/{id}/play/trickplay/thumbnails.vtt", proxyTrickplayVTT(streamKC))
			r.With(title).Get("/items/{id}/play/trickplay/sprite-{n:[0-9]+}.jpg", proxyTrickplaySprite(streamKC))
			// A title's extras (its trailers, teasers, featurettes, …
			// packaged apart from it): an extra's master, its play_path in
			// the item detail, its /play/info - how it plays for the
			// client's caps and q, and where its picture is in the frame,
			// as a title's - and the renditions the master names, proxied
			// to chino-stream's /api/play/{id}/extras/{extraId}/, query and
			// all. The title gate holds a capped viewer to the rating of
			// the title {id}; chino-stream serves an extra only under its
			// own title. An extra has no progress, watched, segments,
			// trickplay or /prewarm.
			r.With(title).Get("/items/{id}/extras/{extraId}/play/master.m3u8", proxyExtra(streamKC, "master.m3u8"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/info", proxyExtra(streamKC, "info"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{rendId:[vas][0-9]+}/playlist.m3u8", proxyExtraRendition(streamKC, "playlist.m3u8"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{rendId:[va][0-9]+}/iframes.m3u8", proxyExtraRendition(streamKC, "iframes.m3u8"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{rendId:[va][0-9]+}/init.mp4", proxyExtraRendition(streamKC, "init.mp4"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s", proxyExtraSegment(streamKC, ".m4s"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt", proxyExtraSegment(streamKC, ".vtt"))
			// An extra is packaged HEVC only, as a title is: for a client that
			// decodes none of its rungs chino-stream's master of it is an
			// on-the-fly one, its rung and audio tracks transcoded from the
			// package under the extra's routes. Proxied as a title's
			// on-the-fly ladder is, with the rungs chino-stream has; the
			// group keeps chi's ^…$ around all three (^high|medium|low$
			// would take highx or xlow).
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{quality:(high|medium|low)}/index.m3u8", proxyHLSQ(streamKC, extraUpstream, "index.m3u8"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{quality:(high|medium|low)}/init.mp4", proxyHLSQ(streamKC, extraUpstream, "init.mp4"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/{quality:(high|medium|low)}/{seg:[0-9]+}.m4s", proxyHLSSegment(streamKC, extraUpstream))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/audio/{audioIdx:[0-9]+}/index.m3u8", proxyHLSAudio(streamKC, extraUpstream, "index.m3u8"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/audio/{audioIdx:[0-9]+}/init.mp4", proxyHLSAudio(streamKC, extraUpstream, "init.mp4"))
			r.With(title).Get("/items/{id}/extras/{extraId}/play/audio/{audioIdx:[0-9]+}/{seg:[0-9]+}.m4s", proxyHLSAudioSegment(streamKC, extraUpstream))
			// Embedded-subtitle stream: extracted on demand by
			// katalog-stream (ffmpeg -c:s webvtt). Proxied here so the
			// player can append ?stream=… and the browser's <track src>
			// works without CORS.
			r.With(title).Get("/items/{id}/play/subtitles/{streamIndex:[0-9]+}.vtt", proxyEmbeddedSubtitle(streamKC))
			// Sidecar (pre-packaged) subtitle file. The subtitles list
			// handler above synthesises URLs that point here; the player
			// then mounts them as <track src>. Stream-token auth so the
			// browser's <track> requests work without OIDC headers.
			r.With(g.subtitle).Get("/play/subs/{id}.vtt", proxySidecarSubtitle(streamKC))
			// A subtitle's styled original (its ASS or SSA script) and the
			// fonts of its package, which the subtitles list offers a
			// player that draws styles (a libass renderer) beside the .vtt:
			// held to a capped viewer's cap by the title they belong to, as
			// a subtitle is.
			r.With(g.subtitle).Get("/play/subs/{id}.ass", proxyStyledSubtitle(streamKC))
			for _, ext := range fontExtensions {
				r.With(g.font).Get("/play/fonts/{id}."+ext, proxyFont(streamKC, ext))
			}
		})
	})

	return r, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// errDatabase is the answer of a route whose read or write of chino-api's
// database failed (storeFailed), with 500: a fixed line, whatever the error
// was.
const errDatabase = "database error"

// errCatalog is the answer of a route whose request to katalog-api failed
// (catalogFailed), with 502: a fixed line, whatever the error was. A route
// that answers a code answers it as the code, with catalogDetail.
const (
	errCatalog    = "catalog unavailable"
	catalogDetail = "the catalog could not be read"
)

// storeFailed answers r, whose read or write of the database failed with
// err: the caller gets errDatabase and 500, and the failure is logged on the
// server (logFailure). A refusal of the account's is answered as
// accountRefused has it: a write, or a read of the lists, which makes the
// default one.
func storeFailed(w http.ResponseWriter, r *http.Request, err error) {
	what := "a write"
	if r.Method == http.MethodGet {
		what = "a read of the lists"
	}
	if accountRefused(w, r, err, what) {
		return
	}
	logFailure(r, "the database", "", err)
	http.Error(w, errDatabase, http.StatusInternalServerError)
}

// accountRefused answers r where err is a refusal of the account's and
// reports whether it did: one whose deletion has begun is no failure,
// answered accountDeleted and not logged; what waited too long for that
// deletion to end (store.ErrAccountBusy) - a write, a read of the lists, a
// stream token, a bug report, an undo of a deletion - is answered 503
// errAccountBusy with Retry-After accountBusyRetry, and logged once by name.
func accountRefused(w http.ResponseWriter, r *http.Request, err error, what string) bool {
	switch {
	case errors.Is(err, store.ErrAccountDeleted):
		writeJSON(w, http.StatusUnauthorized, accountDeleted)
	case errors.Is(err, store.ErrAccountBusy):
		log.Printf("chino-api: %s %s: %s waited on the account's deletion under way; answered 503", r.Method, logline.Route(r), what)
		w.Header().Set("Retry-After", accountBusyRetry)
		http.Error(w, errAccountBusy, http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}

// errAccountBusy is the answer, with 503, to a write that waited for its
// account's deletion under way to end and gave up; accountBusyRetry, in
// seconds, is when to send it again (Retry-After). A deletion can stay open
// for most of a minute, so the write sent again can be busy again.
const (
	errAccountBusy   = "account busy"
	accountBusyRetry = "5"
)

// accountDeleted is the answer, with 401, to a write for an account whose
// deletion has begun (store.ErrAccountDeleted), during the deletion or
// after it: nothing more is kept for it, and the app signs the account out.
// A code of ADR-0023, part 4, that needs no values.
var accountDeleted = codeAnswer{Error: "account_deleted",
	Detail: "the account's deletion has begun: nothing more is kept for it"}

// catalogFailed answers r, whose request to katalog-api failed with err: the
// caller gets errCatalog and 502, and the failure is logged (logFailure).
func catalogFailed(w http.ResponseWriter, r *http.Request, err error) {
	logFailure(r, "katalog-api", "", err)
	http.Error(w, errCatalog, http.StatusBadGateway)
}

// catalogFailedCode is catalogFailed for a route that answers a code (the
// lists, search): errCatalog as the code, with catalogDetail.
func catalogFailedCode(w http.ResponseWriter, r *http.Request, err error) {
	logFailure(r, "katalog-api", "", err)
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"product": "chino",
		"error":   errCatalog,
		"detail":  catalogDetail,
	})
}

// logFailure logs, once, on the server, that upstream (the database,
// katalog-api, …) failed r with err, asked about what where what is not "";
// or, where r's viewer went before upstream answered (the request's context
// is cancelled), that it went, in words of its own. The line has the
// request's method and route, and err's text through logline.Quote. The
// caller's answer is the route's fixed line, whichever it was: a request is
// answered its status also when its viewer went.
func logFailure(r *http.Request, upstream, what string, err error) {
	logFailureAt(slog.LevelInfo, r, upstream, what, err)
}

// logFailureAt is logFailure with the failure logged at level (logErrorAt),
// the WARN or ERROR a route's line is kept at. A viewer who went is logged
// at INFO: no failure of the server's.
func logFailureAt(level slog.Level, r *http.Request, upstream, what string, err error) {
	about := ""
	if what != "" {
		about = " (" + what + ")"
	}
	if errors.Is(r.Context().Err(), context.Canceled) {
		log.Printf("chino-api: %s %s: the viewer went before %s answered%s", r.Method, logline.Route(r), upstream, about)
		return
	}
	logErrorAt(level, r, upstream+" failed"+about, err)
}

// logError logs, on the server, what of r failed with err, where the
// viewer's going plays no part (a call on a context of its own): with the
// request's method and route, and err's text through logline.Quote.
func logError(r *http.Request, what string, err error) {
	logErrorAt(slog.LevelInfo, r, what, err)
}

// logErrorAt is logError at level: a line at INFO is written as chino-api's
// other lines are, through log; one above it through slog, which gives it its
// level (main's JSON handler writes it as "level").
func logErrorAt(level slog.Level, r *http.Request, what string, err error) {
	line := fmt.Sprintf("chino-api: %s %s: %s: %s", r.Method, logline.Route(r), what, logline.Quote(err.Error()))
	if level <= slog.LevelInfo {
		log.Print(line)
		return
	}
	slog.Log(r.Context(), level, line)
}

// listItems queries one of katalog's entity sets based on `?type=`.
//
// When katalog fails it returns an ERROR. It used to answer HTTP 200 with four
// hardcoded sample films and source:"fallback" — so a catalog outage looked to
// every client like a working catalog containing titles that do not exist.
// chino-web filtered them by source=="katalog"; no other client did, so the TV
// and mobile apps rendered fabricated content as real. An empty rail or an
// explicit error is honest; invented content is not.
func listItems(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bearer := bearerFrom(r)
		q := r.URL.Query().Get("q")
		typ := r.URL.Query().Get("type")
		limit := 50
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				limit = n
			}
		}
		offset := 0
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		extra := buildBrowseFilter(r)
		userID, _ := auth.SubjectFromContext(r.Context())

		// fetchPage runs one katalog query for the active type. Albums
		// ignore offset/extra (no filtered endpoint) — fine, they don't
		// use the unwatched path.
		fetchPage := func(lim, off int) ([]katalog.Item, error) {
			switch typ {
			case "series":
				return kc.ListSeriesFiltered(r.Context(), bearer, q, lim, off, extra)
			case "episode":
				// Flat episode listing (katalog's /episodes set). Without
				// this, type=episode fell through to the movies default —
				// so Zap's "episode" pull silently returned movies and the
				// 12k+ packaged episodes never reached the feed.
				return kc.ListEpisodesFiltered(r.Context(), bearer, q, lim, off, extra)
			case "album":
				return kc.ListAlbums(r.Context(), bearer, q, lim)
			default:
				return kc.ListMoviesFiltered(r.Context(), bearer, q, lim, off, extra)
			}
		}

		// Home rails pass ?unwatched=true: drop items the user already
		// finished and BACKFILL from later pages so the rail still returns
		// up to `limit` unwatched items (#189 — "fill it up to 20 again
		// with the next items"). Browse pages omit it so a watched title
		// stays findable for a rewatch. Over-fetch in bounded pages; a
		// rail capped at 20 against a mostly-unwatched library resolves in
		// one katalog round-trip.
		unwatched := r.URL.Query().Get("unwatched") == "true" && userID != ""
		var (
			items []katalog.Item
			err   error
		)
		if unwatched {
			items, err = listUnwatched(r.Context(), st, userID, fetchPage, limit, offset)
		} else {
			items, err = fetchPage(limit, offset)
			if err == nil {
				stampWatchedSlice(r.Context(), st, userID, items)
			}
		}
		if err != nil {
			// 502: katalog is upstream of us and it is what failed. The client
			// can say "the catalog is unavailable" — which is true, actionable,
			// and cannot be mistaken for content.
			catalogFailedCode(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"product": "chino",
			"items":   items,
			"source":  "katalog",
		})
	}
}

func proxyArtwork(kc *katalog.Client, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/artwork/"+id+"/"+kind, bearerFrom(r))
	}
}

func proxyPlay(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/"+id, bearerFrom(r))
	}
}

// proxyPlayInfo surfaces katalog-stream's transcode decision (codecs +
// reason) to the player UI.
func proxyPlayInfo(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/"+id+"/info", bearerFrom(r))
	}
}

// proxyEmbeddedSubtitle forwards a <track src>-targeted request to
// katalog-stream's WebVTT extractor. The browser can't add auth headers
// to <track>, so the auth middleware accepts a ?token= query param and
// this proxy faithfully forwards the inbound query string.
func proxyEmbeddedSubtitle(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		idx := chi.URLParam(r, "streamIndex")
		kc.ProxyStream(w, r, "/api/play/"+id+"/subtitles/"+idx+".vtt", bearerFrom(r))
	}
}

// subtitlesList returns the sidecar subtitle entries for an item with
// URLs the browser can mount as <track src>. katalog-api doesn't have
// a dedicated subtitles route; the data lives inside item-detail under
// include=subtitles. We fetch that, project to a flat list, and
// synthesise a URL per entry pointing at /api/v1/play/subs/{id}.vtt
// (proxied to chino-stream → file on the packages PVC).
//
// Empty list is a valid 200 — items genuinely have no sidecars all the
// time. A catalog that fails is 502 "catalog unavailable", so the player's
// error path shows something meaningful.
func subtitlesList(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		it, err := kc.GetItemDetail(r.Context(), bearerFrom(r), id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if it == nil {
			http.Error(w, "item not found", http.StatusNotFound)
			return
		}
		subs, fonts := subtitlesOf(it)
		out := map[string]any{"subtitles": subs}
		if fonts != nil {
			out["fonts"] = fonts
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// subtitlesOf are the subtitles of it as subtitlesList answers them, and
// the fonts the styled originals are drawn with: only beside one (nil
// otherwise), so a title without them is listed as before.
func subtitlesOf(it *katalog.Item) ([]katalog.Subtitle, []katalog.Font) {
	subs := make([]katalog.Subtitle, 0, len(it.Subtitles))
	for _, s := range it.Subtitles {
		subs = append(subs, sidecarEntry(s))
	}
	if len(it.Fonts) == 0 || !slices.ContainsFunc(subs, func(s katalog.Subtitle) bool { return s.Styled != nil }) {
		return subs, nil
	}
	fonts := make([]katalog.Font, 0, len(it.Fonts))
	for _, f := range it.Fonts {
		fonts = append(fonts, fontEntry(f))
	}
	return subs, fonts
}

// sidecarEntry is a subtitle as the list gives it: with its URL, and with
// the format the URL serves. chino-stream serves a SubRip file at its .vtt
// URL as WebVTT, so a player, which picks its parser by the format, is told
// webvtt for it.
func sidecarEntry(s katalog.Subtitle) katalog.Subtitle {
	s.URL = "/api/v1/play/subs/" + s.ID + ".vtt"
	if strings.EqualFold(s.Format, "srt") {
		s.Format = "webvtt"
	}
	// A styled original is offered beside it, at its .ass URL, in a format
	// chino-stream serves; the entry itself is as before.
	if styledFormats[s.StyledFormat] {
		s.Styled = &katalog.StyledSubtitle{URL: "/api/v1/play/subs/" + s.ID + ".ass", Format: s.StyledFormat}
	}
	s.StyledFormat = ""
	return s
}

// styledFormats are the formats of a styled original chino-stream serves:
// an ASS or an SSA script.
var styledFormats = map[string]bool{"ass": true}

// fontExtensions are the extensions of a font's URL: its format, bin for a
// font of none of them. chino-stream serves each by the catalog's format.
var fontExtensions = []string{"ttf", "otf", "ttc", "woff", "woff2", "bin"}

// fontEntry is a font as the subtitles list gives it: with its URL, whose
// extension is its format.
func fontEntry(f katalog.Font) katalog.Font {
	ext := "bin"
	if slices.Contains(fontExtensions, f.Format) {
		ext = f.Format
	}
	f.URL = "/api/v1/play/fonts/" + f.ID + "." + ext
	if f.Names == nil {
		f.Names = []string{}
	}
	return f
}

// proxyStyledSubtitle forwards GET /api/v1/play/subs/{id}.ass to
// chino-stream, which serves the subtitle's styled original from the
// package; in the stream-token group, as the .vtt is.
func proxyStyledSubtitle(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/subs/"+id+".ass", bearerFrom(r))
	}
}

// proxyFont forwards GET /api/v1/play/fonts/{id}.{ext} to chino-stream,
// which serves the package's font file.
func proxyFont(kc *katalog.Client, ext string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/fonts/"+id+"."+ext, bearerFrom(r))
	}
}

// proxySidecarSubtitle forwards GET /api/v1/play/subs/{id}.vtt to
// chino-stream which reads the file from the packages PVC. Lives in
// the stream-token group so <track src> requests work without OIDC.
func proxySidecarSubtitle(kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		kc.ProxyStream(w, r, "/api/play/subs/"+id+".vtt", bearerFrom(r))
	}
}

// similarItems proxies "More like this" through to katalog-api, then
// stamps the per-user watched_at on each result so chino-web can mark
// already-seen items in the row without a follow-up fetch.
// Upstream 404 (unknown source id) propagates as 404; upstream errors
// surface as 502 so the UI hides the row instead of degrading silently.
func similarItems(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		limit := 12
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 50 {
				limit = n
			}
		}
		items, err := kc.ListSimilar(r.Context(), bearerFrom(r), id, limit)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if items == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		userID, _ := auth.SubjectFromContext(r.Context())
		stampWatchedSlice(r.Context(), st, userID, items)
		writeJSON(w, http.StatusOK, map[string]any{
			"items": items,
			"total": len(items),
		})
	}
}

// itemDetail fetches a single item from katalog, with rich associations
// expanded (genres, cast, subtitles, trailers, extras, segments summary) so
// the detail page renders without follow-up fetches. The player page can
// safely call this too — the extra fields are small. trailers are the links
// to online videos installed clients know; the extras, each with the
// play_path of its master here, are beside them, never in them.
func itemDetail(st *store.Store, kc *katalog.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		item, err := kc.GetItemDetail(r.Context(), bearerFrom(r), id)
		if err != nil {
			catalogFailed(w, r, err)
			return
		}
		if item == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		userID, _ := auth.SubjectFromContext(r.Context())
		stampWatched(r.Context(), st, userID, []*katalog.Item{item})
		writeJSON(w, http.StatusOK, item)
	}
}

func bearerFrom(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}

// listExtensions serves the addon UI-extension contributions for a slot
// (?slot=search.empty), forwarding the caller's bearer to portal-api. Always
// 200 with an array — empty when no portal / no contributions.
func listExtensions(pc *portal.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slot := r.URL.Query().Get("slot")
		exts := pc.SlotExtensions(r.Context(), slot, bearerFrom(r))
		if exts == nil {
			exts = []portal.Extension{}
		}
		writeJSON(w, http.StatusOK, exts)
	}
}
