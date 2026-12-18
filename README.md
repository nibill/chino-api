# chino-api

Backend BFF for the **chino** product of the zaentrum platform. A read-only
Go API that fronts the catalog and streaming services for the chino web, mobile,
and TV clients: browse, search, continue-watching, watchlists, playback
progress, telemetry, and a bug-report pipeline into OpenProject or a GitLab
project.

## Stack

- Go + chi router + `slog`
- OIDC JWT validation via `go-oidc`
- Postgres (pgx) for user-state (playback progress, watch history, watchlists)
- Prometheus metrics
- Distroless container image

chino-api is a pure read consumer: it talks to the catalog service for metadata
and `chino-stream` for playback bytes. Writes never originate here.

## Endpoints

The full surface is the embedded OpenAPI spec, served at `GET /api/openapi.yaml`
and rendered from `internal/http/openapi.yaml`. Highlights:

| Path | Auth | Notes |
|---|---|---|
| `GET /api/healthz` | none | liveness / readiness |
| `GET /api/openapi.yaml` | none | OpenAPI 3 spec |
| `GET /api/config` | none | client app config |
| `GET /api/v1/me` | bearer JWT | the person: their account's id and name, their rights and whether the account has a code ([below](#a-persons-rights)) |
| `DELETE /api/v1/me` | bearer JWT (in the header) | deletes the signed-in person's data and their account ([below](#deleting-an-account)) |
| `GET /api/v1/items` | bearer JWT | catalog browse; with `unwatched=true` (home's rows) it leaves out what the caller has finished and fills the page from the titles after it, four pages at most, so movies and shows, which ask without it, keep a watched title findable |
| `GET /api/v1/items/{id}` | bearer JWT | item detail, cast and crew by role, its trailers and extras |
| `GET /api/v1/search` | bearer JWT | one search: films, series and episodes ranked together, and people apart ([below](#search)) |
| `GET /api/v1/people` | bearer JWT | people search by name |
| `GET /api/v1/people/{id}` | bearer JWT | a person, their details and filmography |
| `GET /api/v1/people/{id}/profile` | bearer JWT or stream token | a person's portrait (`profile_url`) |
| `GET /api/v1/me/continue-watching` | bearer JWT | resume list |
| `POST /api/v1/me/available` | bearer JWT | which of the titles a client keeps the viewer may watch now, in one request ([below](#downloads)) |
| `GET /api/v1/me/settings` · `PATCH /api/v1/me/settings` | bearer JWT | the settings the account keeps ([below](#the-accounts-settings)) |
| `PUT /api/v1/me/lock` · `POST /api/v1/me/lock/check` | bearer JWT | the code that guards the account on a device several accounts share: set, changed or removed, and checked ([below](#the-account-lock)) |
| `GET /api/v1/me/watchlists` | bearer JWT | named watchlists; with `include=counts` each list's titles by kind ([below](#lists-by-kind)) |
| `GET /api/v1/me/watchlists/{listId}` | bearer JWT | a list's titles; with `kind=movie` or `kind=series` those of that kind |
| `GET/POST /api/v1/items/{id}/progress` | bearer JWT | playback progress, a file's ([below](#one-file-several-episodes)); the resume point, none for a finished title ([below](#finished-titles)); a late position never over a newer one ([below](#downloads)) |
| `GET /api/v1/items/{id}/subtitles` | bearer JWT | an item's sidecar subtitles at their URLs, a styled one's script beside it, and the fonts of its package ([below](#styled-subtitles)) |
| `GET /api/v1/play/subs/{id}.vtt` · `.ass` | bearer JWT or stream token | a subtitle's file; its styled original (ASS or SSA) |
| `GET /api/v1/play/fonts/{id}.{ext}` | bearer JWT or stream token | a font of the package, for a player that draws styled subtitles |
| `GET /api/v1/subtitles/languages` | bearer JWT | the instance's subtitle languages, from katalog-manager, kept 5 minutes ([below](#subtitle-languages)) |
| `POST /api/v1/play/events` | bearer JWT or stream token | playback telemetry (the stream token for `sendBeacon`) |
| `POST /api/v1/me/items/{id}/cast-pass` | bearer JWT | a cast pass for one title, good once and for 60 seconds, which the phone hands the TV it casts to ([below](#casting-to-the-tv-app)) |
| `DELETE /api/v1/me/cast-sessions` | bearer JWT | the phone stops casting: every cast session of the person's ends, or with `?item={id}` those of one title ([below](#casting-to-the-tv-app)) |
| `POST /api/v1/cast/session` | a cast pass, in the body | the TV's session of the sender's for that title alone; the routes under `/api/v1/cast/` take it ([below](#casting-to-the-tv-app)) |
| `GET /api/v1/events` | bearer JWT or stream token | live catalog notifications (SSE) |
| `GET /api/v1/notices` | bearer JWT | what addons told the signed-in person, from portal-api — best effort ([below](#notices)) |
| `POST /api/v1/notices/{noticeId}/read` · `POST /api/v1/notices/read-all` · `DELETE /api/v1/notices/{noticeId}` | bearer JWT | one notice read, all read, one deleted — forwarded to portal-api |
| `POST /api/v1/feedback` | bearer JWT | bug report → an OpenProject work package or a GitLab issue (503 when unconfigured) |
| `POST /api/v1/admin/items/{id}/package` | bearer JWT with the admin role | an item's packaging, forwarded to katalog-manager with the bearer |
| `GET /api/v1/admin/items/{id}/package` | bearer JWT with the admin role | the item's processing steps, from katalog-manager |
| `DELETE /api/v1/admin/accounts/{sub}/data` | bearer JWT with the admin role and the account deletion token | what chino keeps of an account an admin deletes on the portal's People page, for portal-api |
| `DELETE /api/v1/admin/accounts/{sub}/deleted?deletion=…` | bearer JWT with the admin role and the account deletion token | that deletion, forgotten, where portal-api then cannot delete the account: the person writes again at once ([below](#deleting-an-account)) |
| `GET /api/v1/admin/accounts/{sub}/lock` · `DELETE /api/v1/admin/accounts/{sub}/lock` | bearer JWT with the admin role | whether an account has a code and since when, never the code; the code cleared ([below](#the-account-lock)) |
| `GET /api/v1/items/{id}/play/info` | bearer JWT or stream token | how the item plays for the client's `caps`; a packaged title's `qualities` |
| `GET /api/v1/items/{id}/play/master.m3u8` | bearer JWT or stream token | the HLS master for the client's `caps` and `q` |
| `POST /api/v1/items/{id}/play/prewarm` | bearer JWT or stream token | warm the variant the client starts on |
| `GET /api/v1/items/{id}/play/{vN\|aN\|sN}/playlist.m3u8` | bearer JWT or stream token | packaged video / audio / WebVTT rendition, its segments next to it |
| `GET /api/v1/items/{id}/extras/{extraId}/play/master.m3u8` | bearer JWT or stream token | an extra's HLS master, its `play_path` ([below](#extras)) |
| `GET /api/v1/items/{id}/extras/{extraId}/play/info` | bearer JWT or stream token | how an extra plays for the client's `caps`, as a title's `/play/info` |
| `GET /api/v1/items/{id}/extras/{extraId}/play/{vN\|aN\|sN}/playlist.m3u8` | bearer JWT or stream token | an extra's renditions, as a packaged title's |

### Search

`GET /api/v1/search?q=` is katalog-api's search for the viewer: the titles
(films, series and episodes) ranked together by how they match the query,
best first, and the people whose names match it, ranked apart, in one
response: `{"items": [...], "people": [...]}`. `types=` names the types of
title (`movie,series,episode` by default; a client that shows no episode
results asks for `movie,series`), `limit=` how many titles (30, at most 100),
`people=` how many people (12, at most 50; 0 none). Each title comes as the
lists send it, poster URLs and `watched_at` included, with `match`: how it
matched (`exact`, `prefix`, `words`, `alternative`, `similar`, `plot`; the
plot only when no title matched). An episode names its `series` (`id`,
`title`, `poster_url`, and `matched`: the series matched by its own title
too), so that a client can show the two as one card. A person comes as
`/api/v1/people` sends them, with `match`. Against a katalog-api without the
search, the types' lists of the query come one after the other, each of up
to `limit` titles, and the people as `/api/v1/people` finds them.

### Parental controls

A viewer whose access token carries `max_rating`, a whole number of years, is
capped at that age (a kid's account); a token without the claim is not, and a
claim that is no whole number of years holds its viewer to the strictest cap,
0 (chino-api says so once in its log). chino-api passes the cap to katalog-api
as `max_rating` on every catalog request, so the lists, search, people,
continue watching and history are served what the cap allows. A stream token
minted for a capped viewer carries the cap in its user part
(`<subject>;max_rating=<age>`, signed with the rest; chino-stream and
katalog-manager verify it as before), so the media routes hold the viewer to
it too.

Every route of one title (detail, segments, more like this, subtitles, a
series' episodes and next episode, artwork, playback, trickplay, a sidecar
subtitle, its styled original and a package's font by the title they belong
to, and the viewer's own progress, watched,
watchlist and like of the title) answers a capped viewer 404 "not found" for a
title its cap does not allow, and for an id that names none, before anything
goes upstream: it asks katalog-api's `GET /api/v1/visible`, kept for 30
seconds. The lists chino-api keeps (watchlists and their counts, likes,
memberships) and chino-stream's Zap feed and packaged ids leave such titles
out. When katalog-api cannot say what a cap allows, a capped viewer is served
nothing (502). A viewer without a cap is served as before. Items carry
`min_age`, `certification` and `certification_country` as katalog-api sends
them, for a badge.

### A person's rights

An access token says what its person may do in five claims
([what a person may do](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#rights)):
`libraries`, a list of library ids; `max_rating`, the cap above; `downloads`,
`false` to switch them off; `max_height`, 480, 720, 1080 or 2160; and
`max_streams`, a whole number from 1 up. chino-api reads all five from every
bearer and answers them in `GET /api/v1/me`, as `rights`, beside `sub`, the
token's `name` and `lock.set`, whether the account has a code (false without
a database). A claim the token does not carry limits nothing and is `null`
there (`downloads` is `true`); one gone wrong counts as the strictest value
(no library, 0, no downloads, 480, 1 stream) and is said once in the log. A
number is read from its text, exactly: one with a fraction, however far down
(`1080.0000000000001`, `12.0000000000000001`), is no whole number and has gone
wrong; `12.0` and `1.2e1` are 12. Of
the five, only the cap holds a person to anything yet. The stream token
carries three of them: its user part is the subject and a mark for each the
person has, in this order: `;libraries=` and the ids joined by commas,
`;max_height=` and the height, then `;max_rating=` and the age, the cap's
last, as chino-stream and katalog-manager read it, each library once and at
most 64 of them ([stream tokens](#stream-tokens)). None is minted for a
subject that holds a `;`, which would read back as a shorter subject with
marks of its own, or a `|`, which ends the user part, or that is longer than
255 bytes: `POST /api/v1/me/stream-token` answers `403` then, as plain text
(an identity provider's subjects are UUIDs). A request made with a stream token has no
downloads or streams of the person's: chino-api holds it to the strictest of
both, downloads off and one stream.

The tests of chino-api's own lists need a PostgreSQL in which they may create
and drop schemas, named by `CHINO_API_TEST_DATABASE_URL`, and are skipped
without it; where `CI` is set, as in the workflow, they fail without it
instead.

### Deleting an account

A person deletes their own account from the app — the app stores ask every
app that makes accounts to offer it — with `DELETE /api/v1/me` and their
bearer, in the `Authorization` header (a `?token=` bearer is refused: a link
someone could be sent). chino-api deletes what it keeps of them — playback
progress, watch history, named watchlists and their items, likes, the legacy
watchlist rows, the settings their account keeps, their account's code and the
counts of its wrong tries — and asks portal-api, with the person's bearer and the
account deletion token (`ACCOUNT_DELETION_TOKEN`, sent as
`X-Account-Deletion-Token`), to delete their account in the platform's realm
(`DELETE /api/portal/me`). The rows are deleted in a transaction committed
only once portal-api has deleted the account, or found it gone already. Once
portal-api has been asked, the deletion goes to its end even where the app
goes before its answer. Where portal-api gives no answer within 20 seconds,
or a 5xx, it is asked once more, and an account it deleted then is answered
gone; a 4xx is not asked again. The two asks and the commit or rollback
after them take at most 55 seconds:

| Answer | When | Deleted |
|---|---|---|
| `200 {"account":"deleted","deleted":{…}}` | portal-api deleted the account | the data and the account; `deleted` counts the rows |
| `200 {"account":"gone",…}` | the account was gone already | the data |
| `409 {"error":"refused","message":…}` | portal-api refuses: the last admin, an administrator of Keycloak itself | nothing; `message` says why, for the person |
| `502 {"error":"account_not_deleted",…}` | portal-api did not answer, or refused the token | nothing: asking again starts over |
| `501 {"error":"account_deletion_unavailable",…}` | no token: accounts here live in an identity provider the platform does not manage | nothing |

The other direction: an admin deleting someone on the portal's People page has
portal-api ask for that person's data first, with the admin's bearer and the
same token: `DELETE /api/v1/admin/accounts/{sub}/data`. On it, as on
`…/deleted` below and the lock's two routes, the account is named by its
subject as it is, also where the caller escaped an `@`, a colon, `=` or `+`
of it in the path. Bug reports already
sent to the tracker are not deleted with an account, and the request log keeps
no bearer (it shows `REDACTED`).

Once an account's deletion has begun, by either route, nothing more is kept
for it. That holds for every write of the person's: one that adds a watch
position, a watched mark, a like, a title to a list or a list; one that
removes any of them or renames a list; a change of the settings, one that
changes nothing too; and a read of the lists, which makes the default one. It
holds for a bug report and a new stream token as well. One sent while the
deletion is open waits for its end, up to 3 seconds; past them it answers
`503` `account busy`, with `Retry-After: 5`, so that the requests waiting on
one account do not hold the database's connections from every other. A
deletion can stay open for most of a minute, so a request sent again can be
busy again. A statement timeout of the database below these 3 seconds would
turn such a wait into a failure, `500`, instead of `503`; the platform's
charts set none. Once
the deletion is committed, that one and any after it with a bearer that is
still valid add nothing and answer `401`
`{"error": "account_deleted", "detail": "…"}`, a code without values. Reads
answer as before. A stream token minted before the deletion runs out by
itself, in 6 hours; it reaches the media, the catalog's events and the
players' telemetry alone, and writes nothing. Until it runs out, the
telemetry sent with it is taken as any other: counted, and logged with the
account's id. Where the database does not answer the check, a stream token
is minted and a bug report taken all the same. To refuse them chino-api keeps
the account's id for an hour, longer than a sign-in's token lives (migration
007, `deleted_accounts`), and nothing else of the account; after the hour a
sign-in of the same id is a new account. A deletion that is rolled back keeps
no id, and the waiting write is written.

An admin's deletion is committed before portal-api deletes the account
itself. Its answer names it, `{"deleted": {…}, "deletion": "…"}`: the
deletion's own value, random and new for each deletion. Where the account's
deletion then fails, the person still has their account, and portal-api is
to ask for that deletion to be forgotten, with the same bearer and token and
the value as a query parameter: `DELETE
/api/v1/admin/accounts/{sub}/deleted?deletion=…` answers `204`, and the
person writes again at once; their data stays deleted, and the account's
code, which an admin's deletion keeps until the account is gone, is still
the account's ([the account lock](#the-account-lock)). Only that deletion is
forgotten: where the id kept is another deletion's (the person's own, made
since), is past its hour, or none is kept, it answers `409`
`{"error": "deletion_not_kept", "detail": "…"}` and the id stays. Without
`deletion`, or with it twice, it is `400`; behind an open deletion of the same
account it waits as a write does, and past 3 seconds answers `503` `account
busy`. Until portal-api asks for it, a failed admin deletion keeps the
person, who still has their account, from writing for up to the hour.

A client offers it as **Delete Account**, asks first and says what goes
(their history, lists and progress, and their account), sends the request with
its bearer, and signs out on `200`; on `409` it shows `message`, on `501` that
accounts are deleted by whoever runs the server. A client that is still
signed in to a deleted account elsewhere signs it out on `401`
`account_deleted`.

### The account's settings

`GET /api/v1/me/settings` answers the settings the account keeps, the same on
every device it signs in on: `{"watchlist_by_kind": false, "home_rows_hidden": []}`,
whether every list shows its movies and its shows apart, `false` while nothing
is set, and the rows of home the person switched off (change 16.C28), by id:
`continue-watching`, `next-up`, `recently-added-movies`, `recently-added-shows`,
`top-rated`; empty, which it is while nothing is set, shows every row.
`PATCH /api/v1/me/settings` with `{"watchlist_by_kind": true}` sets it and
answers the settings as kept; `null` puts it back to `false`. `{"home_rows_hidden":
{"add": ["next-up"], "remove": ["top-rated"]}}` sends the rows a device changed
and no others: the server applies them to the list it holds, so a change made on
another device from an older copy is kept; the list stays each row once, in the
order of home. Either key may be left out, a row already off stays off on `add`
and a row already on stays on on `remove`, and one id in both lists is refused.
They are kept by
the account's subject (migration 006, `account_settings`) and deleted with
its data. A request that is refused changes nothing, the fields beside the
refused one neither, and answers `400` with a code, the values it needs, and a
line for the log; a code that needs no values sends no `values`:

| Answer | When |
|---|---|
| `{"error": "setting_unknown", "values": {"name": "…"}, "detail": "…"}` | a field the store does not keep (the first such, by name) |
| `{"error": "watchlist_by_kind_invalid", "detail": "…"}` | a value of `watchlist_by_kind` that is neither `true`, `false` nor `null` |
| `{"error": "home_rows_hidden_invalid", "detail": "…"}` | a value of `home_rows_hidden` that is not an object of `add` and `remove`, each a list of the ids above (a plain list and `null` are not), or an id in both |
| `bad json`, as plain text | a body that is no JSON object: one that names a field twice, has more than white space after the object, or is longer than 4096 bytes, too |

Without a database nothing is kept: the settings answer their first values, a
`PATCH` the store takes answers `404` `list not found`, as creating, renaming
or deleting a list answers without one, and `GET /api/config` says
`features.watchlist_kinds: false` and `features.home_rows: false`, so the apps
leave the settings out. With
sign-in off (`OIDC_ENABLED=false`) a request has no account: the routes
answer `401`, and `features.watchlist_kinds` and `features.home_rows` are `false`
as well. The apps offer the home group of settings where `features.home_rows` is true.

### The account lock

A person may guard their account with a code of 4 to 8 digits. Where several
accounts are signed in on one device, an app asks for the code of the account
being chosen and has chino-api check it, with that account's bearer; it opens
the account only after `204`. The code is the account's: one code, on every
device. chino-api keeps it as a salted hash (bcrypt, cost 10) by the account's
subject, with when it was set (migration 009, `account_locks`), deletes it
with the account, and never answers it, or the hash: the code comes in
a request's body alone, and no answer, error or log line carries it. The
person's own deletion takes it with their data. An admin's deletion keeps it
until the account is gone: portal-api deletes the data first and the account
after, and where that fails and it has the deletion forgotten (below), the
person still has their account, its code with it. A deletion not forgotten
is the account gone: the code and the counts of its wrong tries are deleted
with the deletion's id, after its hour. Until then a check or a change of
the code is refused as every write of the account is (`401`
`account_deleted`); an admin's clearing clears it.

| Route | For | What it does |
|---|---|---|
| `PUT /api/v1/me/lock` | the person, with their own bearer | sets, changes or removes the code: `{"code": "482913", "current": "1234", "device": "…"}`; `code` null removes it. `204` |
| `POST /api/v1/me/lock/check` | an app, with the bearer of the account being chosen | checks `{"code": "1234", "device": "…"}`: `204` when it is right, `409` `no_code` when the account has none |
| `GET /api/v1/admin/accounts/{sub}/lock` | an admin | `{"set": true, "setAt": "2026-11-03T18:42:00Z"}`, or `{"set": false}` |
| `DELETE /api/v1/admin/accounts/{sub}/lock` | an admin | clears the code: `204`, also when there was none |

`device` is the app's installation id, 16 random bytes in hex. The refusals
are a code, the values it needs and a line for the log, as the settings'
are:

| Answer | When |
|---|---|
| `400 {"error": "code_form", "detail": "…"}` | `code` or `current` is not a string of 4 to 8 digits, or a change does not name `code`; this is no try |
| `403 {"error": "wrong_code", "values": {"triesLeft": 3}, "detail": "…"}` | a wrong `code` to the check, or a wrong `current`: the tries left before none is taken, 4 down to 1 |
| `429 {"error": "locked", "values": {"retryAfterSeconds": 900}, "detail": "…"}`, with `Retry-After` | the fifth wrong code of a device, or the tenth of all the account's devices, and every try for 15 minutes after it: no try is taken |
| `409 {"error": "no_code", "detail": "…"}` | the check, for an account without a code: it is chosen without one |
| `403 {"error": "current_needed", "detail": "…"}` | a change while a code is set, with neither `current` nor a fresh sign-in; this is no try |
| `bad json`, or a line about `device`, as plain text, `400` | a body that is no JSON object, names a field twice or is longer than 1024 bytes; a `device` that is not 32 hex digits |
| a line of plain text, `401` | no bearer, or one in the URL: these four routes take the bearer in the `Authorization` header alone and refuse the deprecated `?token=`, also where a header came with it |
| `account lock busy`, as plain text, `503` with `Retry-After: 1` | every slot for a hash was taken for 2 seconds: no try was taken and nothing changed |

- **Wrong tries** are counted by account and device (migration 009,
  `account_lock_tries`). The first four answer `403` with the tries left; the
  fifth answers `429` itself, and from then every check from that device, and
  every change with a `current`, answers `429` for 15 minutes on the
  database's clock, whatever is sent: a right code is not compared either.
- **By account as well.** The wrong tries of all an account's devices are
  added up: the tenth answers `429`, and no try is taken from any device of
  the account for 15 minutes. So a caller that makes up a device for every
  try has ten tries, not five for each; an account leaves at most ten rows
  and has at most ten wrong codes compared before it waits.
  `retryAfterSeconds` is the time to the later end where both a device and
  the account wait, and `triesLeft` the fewer of the device's and the
  account's.
- **A count ends** with a right code from its device; with every count of the
  account when the code is set, changed or removed, or an admin clears it;
  and by itself, 15 minutes after its last wrong try, when the next try of
  any account deletes its row. So a count left from before never leaves a
  new code with fewer than its five tries.
- **Tries at once.** A try is counted before the code is compared, in a
  transaction that holds the account's row: tries sent at the same moment,
  from one device or many, are the counts' next ones, none is compared past
  the last, and a caller who goes before the answer has used the try.
- **A change** needs `current` while a code is set, unless the bearer's
  sign-in is fresh: its `auth_time` claim is at most 5 minutes before the
  server's clock; one up to a minute after it, an issuer's clock that runs
  ahead, counts as now, and one further ahead is not fresh. That is the
  sign-in's time, not the token's: a token an app renewed is no fresher than
  the sign-in it goes back to, and one without the claim is of no fresh
  sign-in. A fresh sign-in takes no try, so it passes while none is taken:
  someone who forgot the code signs in again and chooses a new one. A
  `current` that is sent is checked with a fresh sign-in too. An account
  without a code takes a first one as it comes.
- **An admin** sees whether a code is set, never the code, and clears it,
  which ends every count of the account. The account is named by its
  subject as it is, also where the caller escaped an `@`, a colon, `=` or
  `+` of it in the path.
- **Hashes at once.** A hash at cost 10 keeps a processor busy for some tens
  of milliseconds, and the same process proxies the streams. So the hashes
  made and compared take a slot each, as many as the process has processors
  (`GOMAXPROCS`), in the whole process. A request waits for one for 2
  seconds, and no longer than its caller does; then it answers `503`
  `account lock busy` with `Retry-After: 1`, before any try is taken. A
  change for an account whose deletion has begun is refused before it
  hashes anything.
- **Once the account's deletion has begun** the lock's writes answer `401`
  `account_deleted`, as every write of the person's.
- **Without a database** the four routes answer `503`.

### Lists by kind

`GET /api/v1/me/watchlists/{listId}?kind=movie` is a list's movies, and
`?kind=series` everything else it holds (its series, its episodes, any other
kind, an id the catalog has no title of), each in the list's order, newest
first; another `kind`, or `kind` given twice, is `400`.
`GET /api/v1/me/watchlists?include=counts` gives each list its `counts`,
`{"movie": 4, "series": 3}`, which add up to its `itemCount`; `include`
given twice is `400`. On both, a query that does not parse (a pair with a
`;`, a bad `%` escape) is `400` `bad query`, as plain text, not read without
the pairs it cannot. The kind is katalog-api's `type` of each title, asked
with the viewer's bearer and cap by `GET /api/v1/items/{id}`, at most 8 at a
time for every viewer together, once while it is being asked whoever else
wants it, and kept an hour from its answer (that katalog-api has no title of
an id, a minute). A request that waits for another's asking of a title asks
it once itself, with its own bearer, where that asking ended in an error (the
other's wait ran out, its bearer was refused, or it had stopped asking) and
its own wait has time left. One request asks about 500 titles at most, waits
5 seconds at most for katalog-api, and gives each of its requests 2; a
request whose viewer has gone before it asks asks nothing. A title whose kind
katalog-api did not say for the request (it failed for it, did not answer in
time, or was past the 500) goes with the shows, under `series`, in that
answer, and is asked again a later time. A request stops asking once
katalog-api has failed it 8 times, its own asking again included; a title it
failed for is asked after the others for a day after it last failed, or after
a request last came across it, asked or not, the one it failed for longest
ago first, so that the titles behind the ones it keeps failing for are asked,
and said, by a later request, and on a later visit within that day by its
first. When katalog-api said none of the
kinds, the answer is `502` and nothing of the list. A capped viewer's lists by kind
leave out what the cap does not allow, as its lists do. `GET /api/config`
says `features.watchlist_kinds` where the account keeps the setting.

### Notices

An addon can tell one person something — "your title is ready". portal-api
keeps the notices and shows each person their own; the apps read and change
them here, and chino-api forwards the viewer's bearer to portal-api's
`/api/portal/me/notices` and keeps nothing of them. It is best effort, as the
slots are: `GET /api/v1/notices` always answers `200` —
`{"notices": [...], "unread": n, "available": true}`, or with no portal-api, or
one that does not answer, an empty list and `"available": false` — so a home
screen that shows notices never fails for them.

| Route | Answers |
|---|---|
| `GET /api/v1/notices` | the person's notices, newest first (they keep their newest 100), `unread`, `available` |
| `POST /api/v1/notices/{noticeId}/read` | `200 {"unread": n}`; reading it again keeps when it was first read |
| `POST /api/v1/notices/read-all` | `200 {"read": n, "unread": 0}` |
| `DELETE /api/v1/notices/{noticeId}` | `204` |

A notice the person does not have is `404 {"error":"not_found"}` — someone
else's is as one there is not; a change portal-api did not make is `502` (it
did not answer) or `503` (none configured), `{"error":"notices_unavailable"}`,
and the notice stays as it was. A notice carries `id`, `addon`, `addonTitle`
and `addonIcon` (whom it is from), `title` (at most 80 characters), `body` (at
most 280, line breaks allowed), `link` and `itemId` (`""` for none), `open`
(`null` for none), `createdAt`, and `readAt` (`null` while unread); the spec
has the schema.

A client shows the title, the body and whom it is from as plain text, never as
markup; follows `link` only to its own server — a path, or an http(s) URL on
the server's origin; opens `itemId` with the item routes, which hold a capped
viewer to their cap; and shows the unread count where the person looks first.
`open`, in place of a link, is a page of the addon's own the notice opens
(chapter 19, section 19.5.6): `{"key": …, "with": {…}}`, the key of the addon's
page for one thing and the values it takes, as text, which portal-api checked
against the addon's declaration as the notice was posted. A client opens it
with portal-api's `GET /api/portal/contributions/chino/{addon}/{key}`, the
values in the query, where the server's list of contributions still names
that page for the person, and else only marks the notice read; a title, where
the notice has one, comes first. chino-api passes `open` on as portal-api
serves it.

### Playback

The play routes proxy chino-stream, query and all: the stream token, `caps`
(what the client decodes, e.g. `avc:2160,hvc:2160,aac,eac3`) and `q` ride on
to every playlist and segment, and so does `v=<versionId>`, which chino-stream
writes onto a package's URIs to pin the session to that version. For a
packaged title chino-stream serves each client one codec family (HEVC when it
decodes it, else H.264) at the heights its decoder takes, the audio groups it
decodes and the subtitle group the package has; `q=<name>` from `/play/info`'s
`qualities` serves one rung, `auto` (the default) the ladder. The rules and the
`/play/info` shape are in chino-stream's README and in the spec (`PlayInfo`,
`PlayQuality`). A quality menu shows `qualities` when it has two or more
entries, by `label`, and reloads the master with `q=<name>`. `pictureArea`
(`PictureArea`) says where the picture is in a frame that keeps black bars
in it - `left`, `top`, `width` and `height`, fractions of the frame served -
for a player that fits the picture to the screen; it is left out where
there is none to say.

A web player on another origin, a Cast receiver among them, plays from the
routes that take a stream token (playlists, segments, subtitles, artwork,
portraits): their answers, errors too, carry `Access-Control-Allow-Origin: *`,
and they answer a preflight (GET, the `Range` header) without a credential.
Their credential is in the URL, never a cookie, so this lets no other site use
a viewer's session. The routes that take a bearer in a header send no CORS
headers, and chino-api passes no upstream's `Access-Control-*` headers on.

### Styled subtitles

`GET /api/v1/items/{id}/subtitles` lists the subtitles of the file an item
plays, each at its `url` in the `format` it serves, which every client plays.
A styled subtitle (an ASS or an SSA script) is packaged as WebVTT like every
other, and its package keeps the script as it was beside it, with the fonts
the original carried. A player that draws styles (a libass renderer such as
JASSUB on the web) opts into them; every other client reads the list as
before.

- An entry whose package keeps its styled original offers it in `styled`:
  `{"url": "/api/v1/play/subs/<id>.ass", "format": "ass"}`.
- `fonts` are the fonts of the package, in their order, each its `id`, its
  `format` (`ttf`, `otf`, `ttc`, `woff`, `woff2`; omitted for none of them),
  the `names` the script asks for it by, and its `url`,
  `/api/v1/play/fonts/<id>.<format>` (`.bin` for a font of no format). A
  JASSUB player hands them on as `availableFonts`, each name lower-cased.
- Both fields are omitted where there is nothing to offer — `fonts` also
  when no subtitle of the list offers `styled`, the fonts being for those
  alone — so a title without them is listed byte for byte as before. The
  item (`GET /api/v1/items/{id}`) says a subtitle's `styled_format` as
  katalog-api does, and has no fonts.
- The script and the fonts are proxied to chino-stream in the stream-token
  group, as a subtitle's `.vtt` is, and a capped viewer is held to the title
  each belongs to. chino-stream serves each from its title's package alone,
  cached by the browser alone (`private`) — a script for good, a font for a
  day, then revalidated by its ETag — and never sniffed (`nosniff`).

```json
{"subtitles": [
  {"id": "3c1f…", "lang": "en", "label": "English", "format": "webvtt", "default": true,
   "url": "/api/v1/play/subs/3c1f….vtt",
   "styled": {"url": "/api/v1/play/subs/3c1f….ass", "format": "ass"}}],
 "fonts": [
  {"id": "9b0e…", "format": "ttf", "names": ["Example Sans", "Example Sans Regular", "ExampleSans-Regular"],
   "url": "/api/v1/play/fonts/9b0e….ttf"}]}
```

### Subtitle languages

`GET /api/v1/subtitles/languages` answers the instance's subtitle languages,
the languages every title is to have a subtitle in as katalog-manager's
settings name them: `{"languages": ["en", "de", "zh-Hans"]}`, BCP 47 tags as
katalog-manager gives them, in the setting's order, and `[]` when none is set.
Nothing else is in the answer.

- They are the instance's, not the viewer's: chino-api asks katalog-manager's
  `GET /api/library/subtitles/languages` with the viewer's bearer and keeps
  the answer for every viewer for 5 minutes, so an admin's change of the
  setting reaches the clients within them.
- After the 5 minutes each request asks again. When katalog-manager does not
  answer then (an error, no answer within 5 seconds, a status other than
  2xx, a body that is not its answer), the last answer is served while it is
  less than an hour old. A failure is never kept, and does not make the last
  answer younger.
- With no answer of the last hour the answer is `502`, a line of text and no
  list. `[]` says none is set; a `502` says nothing of the setting.

### Playback telemetry

`POST /api/v1/play/events` takes the players' events in batches,
`{"sessionId": "…", "events": [{"ts": <ms>, "kind": "…", "itemId": "…", "payload": {…}}]}`,
and keeps none of them: each is a JSON line in the log (`client_ts`, `kind`,
`itemId`, `user` (the caller's subject), `sessionId`, each payload field as
`p_<field>`, credentials `REDACTED`) and is
counted on `GET /metrics`, the cluster-internal scrape. Every kind counts in
`chino_player_events_total{kind}`, a kind the server does not know too. A
payload value is a JSON number or its string, as the TV and mobile apps send
every value.

Five kinds measure how playback goes, the baseline the live rungs of
[ADR-0013](https://github.com/zaentrum/zaentrum/blob/main/docs/adr/0013-live-rungs-safety-net.md)
are judged against:

| Kind | What the server reads | Metric |
|---|---|---|
| `first_frame` | `startup_ms` (the player opening, or Try again, to its first frame), `mode`, `resume`; with `hidden` or `click_to_play` true it is logged, not observed | `chino_player_startup_seconds{mode,resume}`, buckets 0.25, 0.5, 1, 2, 3, 5, 8, 12, 20, 30 s |
| `startup_timeout` | `mode`, `phase`: what the player still waited for when it gave up | `chino_player_startup_timeouts_total{mode,phase}` |
| `rebuffer` | `mode`, `duration_ms`: a stall that began mid-play | `chino_player_rebuffers_total{mode}`, each one; `chino_player_rebuffer_seconds{mode}`, buckets 0.1, 0.25, 0.5, 1, 2, 4, 8, 15, 30, 60 s |
| `bandwidth` | `bps`, the player's estimate while it plays, which leaves out the wait for a segment's first byte; `frag_ttfb_ms`, that wait for the last video segment (the round trip and the origin's time to answer) | `chino_player_bandwidth_mbps{device}`, buckets 1, 2, 4, 8, 15, 25, 40, 80 Mbit/s; `chino_player_segment_ttfb_seconds{device}`, buckets 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8 s |
| `level_switch` | nothing: the rendition on screen changed | `chino_player_events_total` only |

- Labels come from fixed sets, never a user, an item or an address. `mode` is
  `packaged`, `passthrough`, `remux` or `transcode`; `resume` `true` or
  `false`; `phase` `request` (the stream not asked for yet), `playlist`,
  `init`, `first_segment` or `decode` (the segments in, no frame); anything
  else, or nothing, is `unknown`. `device` is `tv`, `mobile` or `desktop`: by
  the `client` the event names (the TV and mobile apps send one), else by the
  request's `User-Agent`; what is not recognised as a TV, a phone or a tablet
  is `desktop`.
- Values are checked: a negative one, or one that is no number, is not
  observed (the rebuffer is still counted); one beyond reason is observed at
  a cap: 600 s for a start or a first byte, 3600 s for a stall, 10 Gbit/s.
- Besides: `chino_player_media_errors_total{code}` (`media_error`),
  `chino_player_quality_switches_total{from,to}` (`quality_switch`),
  `chino_player_resume_outcomes_total{outcome}` (`resume_accept`,
  `resume_decline`), `chino_player_stall_recoveries_total` (`stall_recover`),
  `chino_player_progress_saves_total`, and `chino_api_http_requests_total` and
  `chino_api_http_request_duration_seconds` by route and status: an answer
  cut off with the status it went out with, a handler's panic before any
  as `500`; and `chino_api_cast_answers_refused_total{route,reason}` and
  `chino_api_cast_pass_cleaned_total{route,where}`, a cast session's
  answers from upstream not passed on as they came
  ([below](#casting-to-the-tv-app)).

What chino-web sends, and how often, is in its README.

### Extras

A movie's or a series' extras - its trailers, teasers, featurettes and other
bonus material, each a file of its own that the catalog has packaged for
streaming - come with its detail, `GET /api/v1/items/{id}`, beside
`trailers`, in the order a viewer sees them:

```json
{
  "id": "9c4e7a12-3b5d-4f60-8a91-0e2d4c6b8f13", "type": "movie", "title": "A Film",
  "trailers": [{"site": "YouTube", "external_id": "x1", "url": "https://www.youtube.com/watch?v=x1", "title": "Official Trailer"}],
  "extras": [
    {"id": "1b5c2a8e-6f0d-4c3e-9a51-2d7f0c4b8e01", "kind": "trailer", "title": "Trailer", "language": "en",
     "duration_ms": 33000, "local": true,
     "play_path": "/api/v1/items/9c4e7a12-3b5d-4f60-8a91-0e2d4c6b8f13/extras/1b5c2a8e-6f0d-4c3e-9a51-2d7f0c4b8e01/play/master.m3u8"}
  ]
}
```

- `trailers` stays what it was: the title's links to online videos, `url` and
  all. Installed clients read every entry as such a link (mobile and TV need
  `url`, every client opens it outside the app), so a trailer this server
  plays is never in it: it is an extra.
- An extra is `id`, `kind` (trailer, teaser, featurette, behind-the-scenes,
  making-of, deleted-scene, interview, gag-reel, short, other; a client skips
  kinds it does not know), `title` and, when known, `language` and
  `duration_ms`; a series' extra of one season has `season_number` (0 the
  specials). `local` is always `true`. `extras` is omitted when none plays, and
  while the catalog has no extras yet.
- `play_path` is the extra's HLS master. A client asks for it as for a title's
  master, with `?stream=<token>&caps=<caps>` (`q=<rung id>` for one rung), and
  the master's URIs carry the query on. chino-stream serves it from the
  extra's package, HEVC only as a title's is, and only under its own title; a
  client that decodes none of its rungs gets the on-the-fly master, transcoded
  from the package, its rung (`high`, `medium` or `low`) and audio tracks
  under the extra's own routes. Its routes are in the spec.
- The routes of a title's extras hold a capped viewer to the title's rating:
  the 404 of the title there too.
- Its `/play/info` (`/api/v1/items/{id}/extras/{extraId}/play/info`, the
  same query) is chino-stream's of the extra, as a title's is: how it plays
  for the client's `caps` and `q`, packaged or on the fly, and its own
  `pictureArea`.
- An extra has no progress, watched, segments, trickplay or `/play/prewarm`:
  a player of extras sends none of them, and Continue Watching is not
  touched.
- When an extra is packaged, `GET /api/v1/events` sends its title a note,
  phase `extra.packaged`, and the detail lists it on the next fetch. The
  extras' topic (`<prefix>catalog.extra.packaged`) is tailed by a consumer
  group of its own once it exists on the cluster, asked every minute until
  then, so a cluster not provisioned for extras yet loses none of the other
  notes.

### One file, several episodes

A file can hold several episodes - a double-length finale listed as two -
and is never split: it is packaged once, and the catalog names it on the
episodes it holds. The first of them, the holder, keeps the file; each other
is covered, keeps its own title, overview and artwork, and plays the
holder's package. An episode's detail, the item, a series' episodes and every
list carry it under the catalog's names:

```json
{"id": "e15", "type": "episode", "title": "Finale (1)", "season_number": 5, "episode_number": 15,
 "covers": ["e16"], "episodeEnd": 16}
{"id": "e16", "type": "episode", "title": "Finale (2)", "season_number": 5, "episode_number": 16,
 "coveredBy": "e15"}
```

- `covers` (the others, in episode order) and `episodeEnd` (the last episode
  number the file holds) are on the holder, `coveredBy` (the holder's id) on
  each covered episode. Each is omitted on every other item, and while the
  catalog sends none of them.
- Progress and watched are the file's. A write for any episode of the file -
  `POST /api/v1/items/{id}/progress`, `POST` and `DELETE
  /api/v1/me/items/{id}/watched` - is written for each of them, the same
  position, the same watched or unwatched. Reads stay per episode, and each
  has the file's state. Which episodes a file holds chino-api asks the
  catalog, and keeps a minute; when it cannot say, the write is the
  episode's alone, as before.
- The next episode after a file is the one after its last episode: `GET
  /api/v1/series/{id}/next-episode`, and the up-next cards of Continue
  Watching, never offer an episode of the file just watched. Continue
  Watching has one card for a file: the holder's while it is unfinished.
- Playback needs nothing new: a covered episode's play routes, with its own
  id, serve the holder's package, and a capped viewer is held to the covered
  episode's rating.
- A client can show the holder as `S05E15–16` (`episode_number` to
  `episodeEnd`), and a covered episode as part of it.
- In a series' episode list (`GET /api/v1/series/{id}/episodes`) the holder
  carries `file_duration_ms`: how long its file is, as chino-stream measured
  it from the package. A client shows the file as one entry of that length
  around the episodes it holds; `duration_ms` stays each episode's own.

### Finished titles

A title whose saved position is in its last 5 %, or its last 2 minutes
where that is longer, is finished - never by more than its second half, so
a short is not finished at its first second, and never where its length is
not known. One rule (`store.Finished`) decides it wherever a resume point or
the watched state is served:

- `POST /api/v1/items/{id}/progress` of a finished position marks the title
  watched, as the players' own `POST /api/v1/me/items/{id}/watched` does,
  whichever client played it - but with `"dismiss": true`: a client taking
  a title off Continue Watching saves it at its end, unwatched.
- `GET /api/v1/items/{id}/progress` has no resume point for it:
  `position_sec` is 0, with `"finished": true`, and the clients show Play
  from the start and the watched mark - no Resume, no Start over.
- `GET /api/v1/me/continue-watching` drops a finished film, and puts the
  next episode in a finished one's place: with that one's own resume point
  where it has one, a card like any other in progress; else at 0, `up_next`.

Continue Watching also counts a title finished by its watched mark, where
the mark is no older than the saved position. The players mark a title
where its credits begin, or at 95 %, and go on saving the position after
it; a save of that play (a position no lower than the one before, which
was in the title's second half) moves the mark along to the save's time, so
a title left in its credits is finished. A mark sent after a position of
its play, as the phone sends what it kept offline, takes that position's
time. A lower position starts the title again: it comes back as one being
watched, the mark staying behind. So a mark's `watched_at`, which orders
`GET /api/v1/me/watched`, is the time of the play's last position in its
credits, not of the moment it was marked.

### Downloads

A phone keeps downloads (packaged titles fetched from the playback routes) and
plays them without a connection; `GET /api/config`'s `features.downloads`
says whether it may offer them. Two routes serve it.

- `POST /api/v1/me/available` with `{"ids": [...]}` (at most 500) answers
  `{"ids": [...]}`: the ids asked about that the caller may watch now, in
  their order, each once. A capped viewer is held to its cap as on every
  route of one title - a title above it, an unrated one the catalog's
  setting hides and an id of no title are left out; for a viewer without a
  cap the catalog decides, a title it holds. The phone asks it as the app
  starts and comes to the front, and before a download plays, and deletes
  the downloads the answer leaves out: the library decides, for every
  account, and a parent lowering a child's cap takes what is above it off
  the child's phone. An answer that leaves out every id asked also says how
  many titles of the library the caller may watch, `{"ids": [], "titles":
  n}`: above 0 the empty answer is the library's word, even for an account
  whose only download it is; 0 is a catalog that shows the caller nothing
  (imported anew, reset), and the phone does not take a title off on that
  alone. When the catalog cannot say, the answer is 502 and no ids, and the
  phone deletes nothing.
- `POST /api/v1/items/{id}/progress` takes `played_ms_ago`, the age of the
  position when it is sent, in milliseconds: a position the phone kept while
  it had no connection. It is the position at `now()` minus the age (the
  phone's clock does not matter), written only where the saved one is older,
  and a finished one marks the title watched only where it was written. A
  film finished on the TV stays finished when the phone's earlier second
  comes in later. Without the field a position is now's, written over any,
  as every other client's is.
- `POST /api/v1/me/items/{id}/watched` takes the same `played_ms_ago`, as an
  optional JSON body: a watched mark the phone kept while it had no
  connection. The title is watched at `now()` minus the age, or later where
  it was watched again since. Without a body the mark is now's, as before.
  A mark older than a position of the same play (the phone sends its
  positions first) takes the position's time, as below.
  It also takes `watched_on` (16.C30), the day a mark set by hand was
  watched, `YYYY-MM-DD` in the viewer's time zone, which the request names
  in the query as `tz` (an IANA name, as `GET /api/v1/me/viewings` has it;
  required with `watched_on`). The viewing is at noon of that day in the
  zone, or now where the day is today and noon is still to come. It always
  adds a viewing (a title marked again is a rewatch) and the mark's time is
  the latest viewing's, so a day before it does not move the mark back. A day
  after today in the zone is refused, 400 `watched_on_in_future`; a value
  that is no day, or `watched_on` sent with `played_ms_ago`, 400
  `watched_on_invalid`; a missing or unknown `tz`, 400 in plain text.
- `GET /api/v1/me/viewings` (16.C29) gives each row of the watch history as
  a title with `watched_at`, and `viewing_id`, the id of that viewing (the
  row's `id` is the title's). `PATCH /api/v1/me/viewings/{viewingId}?tz=ZONE` with
  `{"watched_on":"YYYY-MM-DD"}` (16.C31) moves that viewing to another day
  under the rules of `watched_on` above (noon of the day in the zone, or now
  where that noon is still to come; the same 400 codes `watched_on_in_future`
  and `watched_on_invalid`; `tz` required), whether playback or a mark by
  hand recorded it, and answers 204. `DELETE /api/v1/me/viewings/{viewingId}`
  deletes it, 204. Both answer 404 for an id the account does not have. In
  the same transaction the title's mark follows its newest viewing: where
  that viewing's time changed (moved, or the newest deleted) the mark's time
  becomes the new newest viewing's, and with none left it is taken off; a
  change of a viewing that is not the newest leaves the mark as it is (the Watched
  pill goes, the title leaves `GET /api/v1/me/watched` and the history). A
  title taken off by `DELETE /api/v1/me/items/{id}/watched` that has
  viewings does not get a mark back from a change. Only that title's viewing
  changes, not the other titles of a file that plays several.

### Stream tokens

A stream token is `base64url(subject|expiry).base64url(HMAC-SHA256)`, valid 6
hours, so a play URL stays the same while the sign-in renews itself. It is
bound to the person, not to a title, and a capped viewer's `max_rating` rides
in it, signed with the rest. It opens the media and artwork routes, portraits,
`/api/v1/events` and `/api/v1/play/events` — the rows marked "or stream token"
above — and nothing under `/api/v1/me`. It goes in the `?stream=` query of
every segment request, so it is bounded: it names at most 64 libraries,
each once, and is minted for a subject of at most 255 bytes, so no token is
longer than 3,323 bytes. A person whose right `libraries` names more than 64
gets no token: `POST /api/v1/me/stream-token` answers `403` with a sentence
that says the account has more libraries than a stream pass can hold and that
an admin can narrow them, as plain text. Never a token with some of them left
out, which would hide titles without a word. chino-api mints and checks it;
chino-stream and katalog-manager check it with the same key,
`STREAM_SIGNING_KEY` (base64, at least 16 bytes; on the platform the Secret
`zaentrum-stream-signing`). A service started without it makes a key of its
own and logs a warning: its tokens then fail on every other pod and after each
restart.

### Casting to the TV app

The phone casts a title to the Android TV app, and the TV plays it as the
person on the phone, with nobody signed in on the TV (spec change 14.C5,
section 14.6 of the casting chapter). Two values do it, neither of them a
sign-in:

- a **cast pass**, which the signed-in phone asks for, for one title, and
  hands the TV with the request to start: good once, within 60 seconds;
- a **cast session**, which the TV gets for the pass: the sender's, for that
  title alone, until the TV or the phone says casting stopped, 6 hours at
  most.

Each is `cpass_` or `csess_` and 43 characters of base64url (32 random
bytes). The server keeps only their SHA-256. Neither goes in an address: the
pass goes in a body, the session in the header `Authorization: Cast
<session>`. A client keeps both out of its logs.

The numbers:

- an account gets 10 passes a minute;
- an account has 4 sessions at most that have not ended: a pass traded
  beyond them ends the oldest;
- a pass and a session are kept a day after they were made, then deleted
  (at the server's start and hourly); what a pass carries of its title goes
  when it is used or late, what a session carries when it ends or runs out.

**What a session opens** is the routes under `/api/v1/cast/`, and nothing
else:

- no route outside them takes it, as a header, a `?stream=` or a `?token=`;
- no bearer and no stream token opens them;
- each route of a title is held to the session's title (`403
  cast_other_title` for another) and to the sender's age-rating cap, as the
  sender's own requests are (`404` once the title is rated above it).

| Route | What |
|---|---|
| `GET /api/v1/cast/session` | the session's title and end |
| `DELETE /api/v1/cast/session` | casting stopped: the session ends |
| `GET /api/v1/cast/items/{id}` | the title's detail, as the sender was answered it when the pass was made, without its extras |
| `GET /api/v1/cast/items/{id}/subtitles` | its subtitles, styled originals and fonts, at their addresses under `/api/v1/cast/play/` |
| `GET /api/v1/cast/items/{id}/segments` | its intro, recap and credits |
| `GET` · `POST /api/v1/cast/items/{id}/progress` | the sender's resume point; the sender's position written back, with the body and rules of `/api/v1/items/{id}/progress` |
| `POST /api/v1/cast/play/events` | the playback events, as `/api/v1/play/events` |
| `GET /api/v1/cast/items/{id}/poster` · `/backdrop` | its artwork |
| `GET /api/v1/cast/items/{id}/play/…` | its streams: `info`, `master.m3u8`, and every rendition, segment, trickplay and embedded subtitle the master names, as under `/api/v1/items/{id}/play/` |
| `GET /api/v1/cast/play/subs/{id}.vtt` · `.ass`, `GET /api/v1/cast/play/fonts/{id}.{ext}` | the title's subtitles and fonts |

The session sends `Authorization: Cast <session>` on every one of these
requests, the player's segment requests among them. The addresses in the
playlists are relative, so they stay under `/api/v1/cast/`. They carry no
credential: the server takes the TV's `?stream=` and `?token=` off a request
before it goes on.

**A file that holds several episodes.** The position the session writes is
written for every episode of the title's file, as the sender's own write is.
The session reads and plays only its title. The next episode is another
title: the phone casts it with a new pass.

**Example: the phone asks for a pass.** Signed in, for the title it casts:

```http
POST /api/v1/me/items/2b0c…/cast-pass
Authorization: Bearer <the phone's access token>
```

```http
HTTP/1.1 201 Created
Cache-Control: no-store
Content-Type: application/json

{"cast_pass":"cpass_q3V…","item_id":"2b0c…","expires_at":"2026-12-13T20:01:00Z"}
```

The title is asked for by the catalog's id, a lower-case UUID, spelt as
chino-stream compares it with its paths: any other id (upper case,
percent-encoded, with a `;` or a `|`, too long or too short) is `400
cast_item_invalid`, before the catalog is asked anything and before anything
is signed. The title is then checked as on every route of one title: `404`
(plain text "not found") for a title there is not and for one above the
sender's cap, one answer for both. The other answers:

- `429 cast_pass_limit` with `Retry-After: 60` past 10 passes a minute;
- `403 cast_pass_account` for an account whose rights a pass can't carry;
- `401 account_deleted`;
- `502 catalog_unavailable` where the catalog answers for an id spelt
  otherwise;
- `503 cast_unavailable` on a server without a database.

**Example: the TV brings the pass**, with no sign-in:

```http
POST /api/v1/cast/session
Content-Type: application/json

{"cast_pass":"cpass_q3V…"}
```

```http
HTTP/1.1 201 Created
Cache-Control: no-store
Content-Type: application/json

{"cast_session":"csess_Hk2…","item_id":"2b0c…","expires_at":"2026-12-14T02:00:00Z"}
```

Of two TVs that bring one pass at once, one gets the session. A refused pass
is answered with a code and a detail the TV hands the phone, to show under
**details** (section 14.5):

| Status | `error` | When |
|---|---|---|
| `400` | `cast_pass_missing` | the body is no JSON object with a `cast_pass` |
| `401` | `cast_pass_unknown` | no such pass was made, or it was deleted, a day after it was made |
| `409` | `cast_pass_used` | the pass was used before, or the phone stopped casting before it was brought |
| `410` | `cast_pass_expired` | the pass is older than 60 seconds |
| `403` | `title_not_allowed` | the title is rated above the sender's cap since the pass was made; the pass is not used by it |
| `401` | `account_deleted` | the sender's account is being deleted |
| `502` | `catalog_unavailable` | the catalog could not say what the cap allows; the pass is not used by it |

For example `{"error":"cast_pass_used","detail":"the cast pass was used
before"}`.

**Example: the TV plays.** Every request of the session carries its
header:

```http
GET /api/v1/cast/items/2b0c…/play/master.m3u8?caps=hevc,eac3&q=high
Authorization: Cast csess_Hk2…
```

The answer is the master the sender would get for those `caps`. For a
session that ended, ran out or was never made, every route answers `401
cast_session_invalid`, and `401 cast_session_missing` for a request without
the header. The TV then forgets the session.

**Example: the TV writes the position back.**

```http
POST /api/v1/cast/items/2b0c…/progress
Authorization: Cast csess_Hk2…
Content-Type: application/json

{"position_sec":1312,"duration_sec":6120}
```

`204`. It is the sender's position, written as theirs: a finished end marks
the title watched.

**Example: casting stops.**

```http
DELETE /api/v1/cast/session
Authorization: Cast csess_Hk2…
```

`204`. The session opens nothing after it.

**Example: the phone stops the cast.** Signed in, for every session of the
person's, or with `?item=` for those of one title:

```http
DELETE /api/v1/me/cast-sessions?item=2b0c…
Authorization: Bearer <the phone's access token>
```

`204`. Each of those sessions ends, and a pass for the same not brought yet
is used up: the TV's next request is `401 cast_session_invalid`. Another
account's sessions go on.

**Upstream.** chino-stream and katalog-manager know no cast session. A
session's media request goes to them with an upstream pass of chino-api's,
signed with `STREAM_SIGNING_KEY` like a stream token:

- its user part is `<sender>;cast=<session number>;item=<title id><the
  sender's marks>`: the item mark right after the session, the sender's
  rights after it, the cap last, as chino-stream's README spells it under
  "Stream passes". chino-stream answers the pass for that title alone, its
  subtitles and fonts among it, and `403` for any other;
- it goes to chino-stream in the header `Authorization: Stream <pass>`, and
  nothing in `?stream=`; to katalog-manager, for the title's `poster` and
  `backdrop`, in `?stream=`, the one place it takes a pass;
- nothing of the TV's own goes with it: not its `Authorization`, not a
  `stream` or `token` in its query (by their names as the query decodes
  them, `%73tream` among them); the rest of the query goes on as it is;
- it is minted for a window of 5 minutes and runs out at the end of the
  window after it (5 to 10 minutes), or with the session where that is
  sooner: every request of a session within one window has the same pass,
  and a session that ended gets none, so the last one runs out within 10
  minutes;
- chino-api takes no such pass on its own routes.

With the pass in the header, chino-stream writes it into no answer: not the
addresses of a playlist, not `/info`, not a header. What chino-api still does
to an answer is decided by its route, never by the type upstream gives it:

| Routes under `/api/v1/cast/items/{id}/` and `/api/v1/cast/play/` | Kind | What reaches the TV |
|---|---|---|
| `play/info`, `play/master.m3u8`, every `index.m3u8`, `playlist.m3u8` and `iframes.m3u8`, `sN/seg-N.vtt`, `trickplay/thumbnails.vtt`, `subtitles/{n}.vtt`, `subs/{id}.ass`, and `subs/{id}.vtt` of a text subtitle | text | always held (8 MiB at most) and cleaned of the pass, whatever its type; asked for whole |
| the segments (`….m4s`), the init segments (`init.mp4`), the progressive `play`, `trickplay/sprite-N.jpg` | media bytes | a video's, an audio track's (not a playlist's) or a picture's bytes as they come, unread, of any size, the TV's `Range` passed on; any other type held and cleaned as text |
| `subs/{id}.vtt` of a bitmap subtitle (PGS, VobSub, DVB), `fonts/{id}.{ext}` | file bytes | the file as it comes, unread, of any size, when it is of its own types (`application/pgs`, `application/x-vobsub`, `application/dvb-subtitles`; a font type or `application/octet-stream`); any other type held and cleaned as text; asked for whole |
| `poster`, `backdrop` (katalog-manager's) | picture | a picture's bytes as they come, watched for the pass, which went there in `?stream=`; any other type held and cleaned as text; asked for whole |

- Which of a title's subtitles is a bitmap's is what the catalog recorded
  for its format (`pgs`, `vobsub`, `dvb`) when the pass was made, and the
  session keeps it; what upstream says of an answer does not change it.
- Media and file bytes are not read: they go to the TV as chino-stream sends
  them, with no copy and nothing held back.
- A picture is watched: its last few bytes are held back until the next are
  seen, and one found to hold any piece of the pass is `502`, or cut off
  where bytes of it went out, before that piece.
- An answer that would go as it comes but comes with a `Content-Encoding`
  (other than `identity`) is `502`: it can't be read, and nothing of it goes
  to the TV.
- A held answer that is a part (`206`, a `Content-Range`,
  `multipart/byteranges`), compressed, longer than 8 MiB, or holding the pass
  in a form the cleaning can't take out (percent-encoded, character by
  character among them) is answered `502`, and nothing of it goes to the TV.
- No response header holds the upstream pass: a header that holds a piece
  of it, as it is or percent-encoded, is dropped.
- Upstream's `401`, a refusal of chino-api's own pass, is `502 playback
  unavailable` to the TV: the TV's session is not what was refused, and it
  goes on.
- Each answer refused or cut off, and each one the pass was taken out of, is
  logged on one line with its route and the session's number, never the
  pass, and counted: `chino_api_cast_answers_refused_total` by route and
  `reason` (`pass`, `pass_cut`, `part`, `encoded`, `too_long`,
  `upstream_refused`), and `chino_api_cast_pass_cleaned_total` by route and
  where (`body`, `header`). With chino-stream as it is, each is a fault
  upstream.
- The TV's `Range` goes upstream only on the routes of media bytes;
  `If-Range` goes upstream on none.
- The path parameters that go upstream take only the shapes chino-stream
  serves: a rung is `high`, `medium`, `low`, `copy`, `video`, `audiocopyN` or
  `surroundN`, a stream index digits; anything else is `404`, and nothing
  goes upstream.
- The session is checked once a request: the progressive `play` the TV
  started before casting stopped plays on to its end.
- The upstream pass's 5 to 10 minutes are counted by chino-api's clock and
  checked by chino-stream's: a clock of chino-stream's ahead by more than a
  few minutes makes its requests fail late in each window, as `401`s
  upstream (`502` to the TV).
- A chino-stream older than the header pass refuses every request of a cast
  session, `401` upstream and `502` to the TV, until one that takes it
  serves: the two are released together.
- katalog-manager does not read the item mark: the pass it gets opens any
  title's pictures there, for its 5 to 10 minutes.

Every answer under `/api/v1/cast/` is `Cache-Control: private` (`no-store`
where it carries a credential), upstream's `public` replaced, and
`X-Content-Type-Options: nosniff`: the addresses carry no credential, so no
shared cache may keep them.

The TV never holds a credential that opens more than its title.

### When something fails

What failed is logged on the server, once, on one line: the request's
method and route (its path, quoted, where it has none), and the error's text
with its credentials blanked out (a URL's userinfo and every query value,
a search's words among them, and a fragment's; `Basic` and `Bearer`
credentials; credential headers quoted in text, as `Name: value`,
`name=value` or `name = value`: `Authorization` and `Proxy-Authorization`
as HTTP writes them to the value's end, and in any other case where what
follows the name has a value's shape, so that prose naming one stays, and
every pair of a cookie line, one with a space in it too; the JSON fields
`token`, `access_token`, `accessToken`, `refresh_token`, `refreshToken`,
`id_token`, `idToken`, `stream_token`, `jwt`, `session`, `password`,
`secret`, `client_secret`, `clientSecret`, `api_key`, `apikey`, and those
named for the headers, `authorization`, `proxy-authorization`, `cookie`,
`set-cookie`, `x-account-deletion-token` and `x-api-key`), its control
characters escaped and cut to 256 bytes. The lines of a notice's change,
the subtitle languages and a bug report's screenshot and fingerprint are at
`WARN`, those of account deletion at `ERROR` (`WARN` where portal-api is
asked once more); a viewer gone before the answer is no failure, at `INFO`.
The caller gets a fixed line that says what it cannot have, never the
error's text.

- katalog-api failing a route answers `502` `catalog unavailable`, as plain
  text; the lists (`GET /api/v1/items`) and search answer it as their code,
  `{"product": "chino", "error": "catalog unavailable", "detail": "the
  catalog could not be read"}`.
- An upstream the media routes forward to that does not answer: `502`
  `playback unavailable` (chino-stream) or `artwork unavailable`
  (katalog-manager's artwork, portraits too). Its error answer keeps its
  status and is answered a line of chino-api's own, as plain text: the same
  line for `500` or more, the status's words (`Not Found`) below; of its
  headers only `Retry-After` (seconds or an HTTP date) and `Content-Range`
  (`bytes …/…`) go on, and the first bytes of an answer of `500` or more
  are logged, but for a `503` with a `Retry-After` (busy: a player asks
  again). An answer below `400` goes on with its body and, of its headers,
  `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Range`,
  `Accept-Ranges`, `Cache-Control`, `Expires`, `ETag`, `Last-Modified`,
  `Vary` and `Retry-After`, with `X-Content-Type-Options: nosniff`. Its
  `Content-Type` goes on only as a type the media routes serve: video,
  audio, fonts, images but SVG, the playlists
  (`application/vnd.apple.mpegurl`, `application/x-mpegurl`), `text/vtt`,
  the subtitle formats (`text/x-ssa`, `application/pgs`,
  `application/x-vobsub`, `application/dvb-subtitles`), `text/plain`,
  `application/json`, `application/octet-stream` and `multipart/byteranges`,
  never one of `+xml`; of its parameters only a `charset` of `utf-8` and the
  `boundary` of `multipart/byteranges`. Any other type, or none, goes on as
  `application/octet-stream`. An answer the upstream breaks off is logged;
  where nothing of it has gone out yet it is `502` with the upstream's line,
  and where bytes of it have the caller's is cut off too, never ended as if
  whole. No upstream's redirect is followed: here a `3xx` goes on as its
  status, without its `Location`; on the other routes it is a failure, as
  any status the call does not take, but for an admin's packaging, whose
  answer goes on as katalog-manager gives it, but for a redirect's
  `Location`. A capped viewer's Zap feed or
  packaged ids that are not their list, that chino-stream breaks off, or
  that are longer than the 8 MiB held of them to be filtered, are `502`
  `playback unavailable`. An admin's packaging that
  katalog-manager does not answer: `502` `packaging unavailable`.
- A bug report the tracker (OpenProject or GitLab) does not take: `502` `bug reports unavailable`.
- portal-api failing account deletion or a notice's change is answered as
  [Deleting an account](#deleting-an-account) and [Notices](#notices) say;
  its refusal of a deletion (`409`) carries its `message` for the person.
- A bearer that does not verify (expired, not signed by `OIDC_ISSUER`'s
  keys, malformed) is `401` `invalid token`, and one made for another
  audience than `OIDC_AUDIENCE` `401` `invalid token: wrong audience`, as
  plain text. Where `OIDC_ISSUER` does not answer its sign-in discovery
  (within 10 seconds) a bearer is `503` `oidc provider unavailable`. A
  discovery that failed is not kept: a bearer a second after it has it
  asked again, one in between is answered the failure at once, and the
  failure is logged at most once a minute. A fetch of the issuer's keys
  ends after 10 seconds too, and the next bearer has them asked for again.
  A write for an account whose deletion has begun is `401`
  `{"error": "account_deleted", "detail": "…"}`, and one that waited for
  that deletion to end more than 3 seconds `503` `account busy`, as plain
  text, with `Retry-After: 5` ([Deleting an account](#deleting-an-account)).
- A route that answers its read or write of the database failing answers
  `500` `database error`, as plain text, whatever the error. Account
  deletion answers its own: `DELETE /api/v1/me` `500`
  `{"error": "data_not_deleted", "message": …}`, and
  `DELETE /api/v1/admin/accounts/{sub}/data` `500` `the data could not be
  deleted`. Where a read of it only adds to an answer, a failure leaves that
  out and the route answers as without it: the viewer's `watched_at` on the
  titles a route lists; the episode last watched that
  `GET /api/v1/series/{id}/next-episode` goes on from without `after` (it
  answers the first episode then); on Continue Watching, which episodes
  after a finished one are watched, and the next one's resume point. A bug
  report whose fingerprint cannot be kept is filed all the same.
- A request whose viewer goes before the database or an upstream has
  answered is answered as one that failed, its status and its line, and is
  logged once as the viewer having gone before the answer.

## Local development

```bash
go run ./cmd/server
# in another shell
curl -sS http://localhost:8080/api/healthz
```

Disable OIDC for local poking:

```bash
OIDC_ENABLED=false go run ./cmd/server
curl -sS http://localhost:8080/api/v1/items
```

Where a client cannot set an `Authorization` header (an `<img>` or `<video>`
URL, `sendBeacon`, an `EventSource`), it authenticates with `?stream=<token>`,
a stream token from `POST /api/v1/me/stream-token`. The bearer in the URL
(`?token=`) is deprecated: it is still accepted in this release and goes in
the next. The request log shows credential values as `REDACTED`.


When `PG_URL` is empty, progress and telemetry endpoints answer gracefully but
do not persist — keeps local dev simple — and `features.watchlist_kinds` is
`false`, as the account keeps no settings then ([how a failing database
is answered](#when-something-fails)). When `OPENPROJECT_TOKEN` is empty the
feedback endpoint answers 503 and clients keep the feature off: `GET /api/config`
says so in `features.feedback` (`true` only with a token), so a client can hide
its bug-report entry points before anyone tries. With `FEEDBACK_KIND` `gitlab`
a report is an issue in the GitLab project `FEEDBACK_PROJECT` (its path or id)
at `OPENPROJECT_URL`, filed with `OPENPROJECT_TOKEN`, a project access token:
the work package's subject and text, and the labels `report`, the app (`web`,
`mobile`, `tv`) and the way it came (`manual`, `error`, `crash`, `player`);
the screenshot is then uploaded to the project and shown in the issue's first
note. What the app sends is written so that GitLab acts on none of it: the
person's words are a quote, an automatic report's text a fenced quote, values
one line, `@` broken by a zero-width space, and `\`, `!`, `[`, `]`, `<` and
`&` escaped, so that no quick action runs, nobody is mentioned (`&#64;` is an
`@` too) and no outside image shows. The title, which GitLab does not read as
markdown, is one line with a zero-width space after `@` and `&`. The answer has the issue's number and an empty `url`. A
recurrence joins its ticket only in the tracker it was filed in (the row's
`tracker`: `openproject`, as for every row of before, or a hash of the
GitLab's address and project), so after a switch the same failure opens a new
ticket. In GitLab it joins its issue only in the project it was filed in: the
row keeps the project's numeric id, as GitLab answered the new issue
(migration 010), and a recurrence asks GitLab for the id of the project at the
path first. A project deleted and made again at the same path has another id,
and starts its issue numbers again, so there the same failure opens a new
issue instead of a note on another report's; so does a row of before, which
keeps no id. The screenshot and every note go to the project by its id. A
GitLab that refuses the token or the project (401, 403 or 404 on a new issue
or on the project's id, 401 or 403 on a note) is logged at ERROR, once a
minute at most. A `FEEDBACK_KIND` that
is neither `openproject` nor `gitlab`, or `gitlab` without its address,
project or token, or with an address that is not https (http only on
localhost), names a user, a query or a fragment, or ends in `/api/v4`, or a
project that begins or ends with `/`, takes no reports, and chino-api logs why
once when it starts, naming the keys and never their values.

`features.downloads` says whether a client may offer downloads, a packaged
title kept on a phone to play without a connection: `true` unless
`DOWNLOADS_ENABLED` is `false` (or `0`, `no`, `off`). A download is fetched from
the playback routes, as a stream is, so the switch changes nothing else on the
server; a client offers no download while it is `false`.

`features.extensions` says whether the platform serves the apps what its addons
add to them: portal-api's `GET /api/portal/contributions/chino` and the routes
under it, which a portal-api of the same release serves. `true` unless
`EXTENSIONS_ENABLED` is `false` (or `0`, `no`, `off`); a client asks nothing of
those routes while it is `false`.

`oidcRedirectUris.mobile` names the redirect URIs registered for the phone app's
client (`oidcClientId.mobile`): those of `OIDC_REDIRECT_URIS_MOBILE`, and no field
where it names none. An identity provider takes the exact string only, so a phone
app signs in through its own, its app id and `:/oauth/callback`, where it is named
here, and else through `cloud.nalet.chino:/oauth/callback`. Register a URI with the
provider first, and name it here after.

## Configuration

Configured entirely through environment variables (see `internal/config`).
An upstream's base address (`KATALOG_BASE_URL`, `STREAM_BASE_URL`,
`ARTWORK_BASE_URL`, `KATALOG_MANAGER_URL`, `PORTAL_BASE_URL`,
`OPENPROJECT_URL`) is read without the slashes it ends in.

| Var | Purpose |
|---|---|
| `ADDR` | listen address (default `:8080`) |
| `OIDC_ISSUER` / `OIDC_AUDIENCE` / `OIDC_ENABLED` | OIDC JWT validation |
| `OIDC_REDIRECT_URIS_MOBILE` | the redirect URIs registered for the phone app's client, separated by commas (`/api/config`'s `oidcRedirectUris.mobile`; empty by default, and the field is left out) |
| `KATALOG_BASE_URL` | catalog metadata service |
| `STREAM_BASE_URL` | chino-stream (HLS / trickplay / play info) |
| `ARTWORK_BASE_URL` | katalog-manager, for artwork |
| `KATALOG_MANAGER_URL` | katalog-manager, where the admin packaging routes go with the admin's bearer and the subtitle languages are asked for with the viewer's (default `http://katalog-manager-api`; `ANALYZER_BASE_URL`, its former name, is read when it is unset) |
| `PG_URL` | Postgres URL for user-state (optional) |
| `ADMIN_ROLE` | the realm role (`realm_access.roles` of the access token) that opens `/api/v1/admin/*` (default `zaentrum-admin`, as katalog-manager and the portal) |
| `ADMIN_SUBJECTS` | deprecated: comma-separated OIDC `sub` values let through `/api/v1/admin/*` besides the role; empty by default, and it goes in a coming release |
| `OPENPROJECT_URL` / `OPENPROJECT_TOKEN` / `OPENPROJECT_PROJECT_ID` / `OPENPROJECT_BUG_TYPE_ID` | feedback pipeline (optional); the URL and the token are the GitLab's too, with `FEEDBACK_KIND` `gitlab` |
| `FEEDBACK_KIND` / `FEEDBACK_PROJECT` | the tracker reports go into: `openproject` (or empty) or `gitlab`, and the GitLab project's path or id (optional) |
| `DOWNLOADS_ENABLED` | whether `/api/config` lets the apps offer downloads (`features.downloads`; default `true`) |
| `EXTENSIONS_ENABLED` | whether `/api/config` says the platform serves what its addons add to the apps (`features.extensions`; default `true`, as a portal-api of the same release serves it) |
| `STREAM_SIGNING_KEY` | shared HMAC secret for signed `?stream=` URLs, base64, at least 16 bytes (optional: unset, a key of this process's own — [stream tokens](#stream-tokens)) |
| `ACCOUNT_DELETION_TOKEN` | the token chino-api and portal-api delete an account with (Secret `zaentrum-people`, key `deletion-token`, on the platform); empty: `DELETE /api/v1/me` answers 501 |
| `PORTAL_BASE_URL` | portal-api, for addon slots, notices and account deletion (default `http://portal-api`) |

## Layout

```
cmd/server/main.go                  process entry
internal/config/                    env wiring
internal/http/router.go             chi router + middleware
internal/http/openapi.{go,yaml}     embedded OpenAPI spec
internal/http/                      browse / watchlists / progress / feedback / ... handlers
internal/auth/                      Bearer JWT verifier + stream-token middleware
internal/katalog/                   catalog + people read clients
internal/store/                     Postgres store + SQL migrations
internal/openproject/               minimal OpenProject client (feedback)
internal/gitlab/                    minimal GitLab client (feedback into a project's issues)
internal/metrics/                   Prometheus surface
k8s/                                sample Deployment / Service / Route / ServiceMonitor / Dashboard
Dockerfile                          distroless multi-stage build
```

## Build the container

```bash
docker build -t zaentrum/chino-api .
```

The `k8s/` manifests are samples. Build and push the image to your own registry,
adjust the env values and hostnames for your environment, and deploy.

## License

[MPL-2.0](LICENSE).
