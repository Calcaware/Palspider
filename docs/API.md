# Palspider HTTP API

Palspider exposes a small, scriptable JSON API alongside its web UI. Every
JSON response is `application/json` with a `X-Content-Type-Options: nosniff`
header. Error responses use the shape `{"error":"<message>"}` with a non-2xx
status code. The one non-JSON endpoint is `GET /sitemap.xml`, which returns
`application/xml`.

This document describes version `0.2.0` of the API. Version is also reported
at runtime by `GET /api/health`, `GET /api/status`, and the
`X-Palspider-Version` response header on every HTTP response.

The project follows a simple compatibility policy: keep the existing JSON
fields stable for supported endpoints and publish the semantic version in the
response header plus the status payload. Breaking changes should be introduced
with a new API version or compatibility notes in release documentation.

## Conventions

- Base URL: `http://<host>:<port>` (default port `3000`).
- All JSON request bodies must be no larger than 1 MB. Oversized or malformed
  bodies are rejected with `400`.
- Query parameters are read via `r.URL.Query()`; repeated parameters use the
  first value.
- Read-only endpoints (`GET`/`HEAD`) send `Access-Control-Allow-Origin: *` so
  browsers on other origins can call them. Mutating endpoints (`POST`,
  `DELETE`) never send a CORS header.
- When `PALSPIDER_AUTH=user:pass` is set, `POST` and `DELETE` requests must
  carry matching HTTP Basic credentials (`Authorization: Basic ...`). Failing
  that, the server responds `401` with a `WWW-Authenticate: Basic
  realm="palspider"` header. `GET` and `HEAD` requests stay open so the web
  UI, the peer mesh, and health checks continue to work. See
  "Authentication" below.

### Common status codes

| Code | Meaning |
|---|---|
| `200` | Success. |
| `202` | Accepted (used by `POST /api/crawl` and `POST /api/crawl/requeue`). |
| `400` | Bad request: missing/invalid parameter or body. |
| `401` | Missing or wrong credentials (only when `PALSPIDER_AUTH` is set). |
| `404` | Unknown `/api/*` path. |
| `405` | Method not allowed for a registered path. |

## Endpoints

### `GET /api/health`

Liveness probe. Useful for orchestrators, Docker health checks, and the
peer-validation handshake.

```json
{
  "status": "ok",
  "app": "palspider",
  "version": "0.2.0"
}
```

### `GET /api/status`

Engine statistics and crawl state.

No parameters.

```json
{
  "app": "palspider",
  "version": "0.2.0",
  "documents": 1204,
  "terms": 18450,
  "visited": 1289,
  "queueSize": 0,
  "active": 0,
  "paused": false,
  "peers": 2,
  "hostStats": {
    "example.com": {
      "requests": 12,
      "successes": 11,
      "failures": 1,
      "lastError": "HTTP 404",
      "lastSeen": "2026-10-28T08:12:05Z"
    }
  }
}
```

Field meanings:

| Field | Type | Meaning |
|---|---|---|
| `documents` | int | Number of indexed documents. |
| `terms` | int | Number of distinct index terms. |
| `visited` | int | URLs discovered so far (pending items move to visited when dequeued). |
| `queueSize` | int | URLs currently waiting to be crawled. |
| `active` | int | Workers currently processing a URL. |
| `paused` | bool | Whether workers are paused. |
| `peers` | int | Number of registered peers. |
| `hostStats` | object | Optional per-host request counts, failures, last error, and last fetch time. |

### `GET /api/search`

Full-text search over the inverted index. The response is always a JSON
array, even when nothing matched (an empty array `[]`).

Query parameters:

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `q` | (required) | - | Query terms. Leading/trailing whitespace is trimmed. Enclose words in double quotes to boost exact contiguous phrase matches, for example `q=%22search+engine%22`. Empty or missing `q` is a `400` error. |
| `limit` | `10` | `1` to `100` | Maximum number of results to return. Values above `100` are clamped to `100`; non-numeric or less than `1` are `400` errors. |
| `offset` | `0` | `0` to `99` | Number of results to skip before returning. The searchable window is capped so that `offset + limit` never exceeds `100` (the limit is reduced if needed). `offset >= 100` is a `400` error. |
| `host` | unset | any host name | Restricts results to a specific host or subdomain, such as `example.com` or `docs.example.com`. |
| `path` | unset | any path prefix | Restricts results to URLs whose path starts with the supplied prefix, such as `/docs` or `/blog`. |
| `sort` | `relevance` | `relevance`, `newest`, `oldest`, `most_linked` | Orders the matched results by score, recency in the index, or inbound link count. Values are case-insensitive and may use spaces or hyphens, such as `most linked` or `most-linked`. |
| `remote` | `0` | `0`, `1`, `true` | When `1` or `true`, results are also fetched from every registered peer (see peer fan-out). Defaults to local search only. |

Pagination metadata is also reported in response headers:

- `X-Palspider-Count`: number of results in this response page.
- `X-Palspider-Offset`: offset used for the request.
- `X-Palspider-Limit`: effective limit for this page.
- `X-Palspider-Total`: total matching results for the unpaged query after filters are applied.

Example:

```sh
curl 'http://localhost:3000/api/search?q=node&limit=5&offset=0'
```

```json
[
  {
    "id": 1,
    "url": "https://nodejs.org",
    "title": "Node.js",
    "text": "Node.js is a JavaScript runtime built on V8...",
    "score": 0.87,
    "linkCount": 14
  },
  {
    "id": 42,
    "url": "https://expressjs.com",
    "title": "Express.js",
    "text": "Express is a minimal and flexible Node.js web application framework...",
    "score": 0.31,
    "linkCount": 6,
    "peerSource": "http://192.168.1.5:3000"
  }
]
```

Result object fields:

| Field | Type | Meaning |
|---|---|---|
| `id` | int | Local document ID. |
| `url` | string | Canonical page URL. |
| `title` | string | Page title (case preserved). |
| `text` | string | Extracted page text. |
| `score` | float | TF-IDF link-weighted score, rounded to two decimals. |
| `linkCount` | int | Number of inbound links discovered so far. |
| `peerSource` | string | Present only for results fetched from a peer (`remote=1`); the peer's URL. |

The web UI selects a text excerpt around query matches and highlights the
matched terms. Snippet rendering escapes indexed page content before adding
highlight markup.

### `GET /api/related`

Finds indexed pages with the most overlapping content terms for a source URL.
The source URL must already be indexed. The response is an array of result
objects using the same fields as `/api/search`; `score` is the binary-term
cosine similarity.

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `url` | (required) | absolute `http` or `https` URL | Indexed source page. |
| `limit` | `5` | `1` to `20` | Maximum number of related pages; values above `20` are clamped. |

### `GET /api/export`

Exports indexed documents in ascending document ID order. Useful for backups,
migrations, and offline analysis. The default response is a JSON array, even
when no documents are indexed (an empty array `[]`).

Query parameters:

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `limit` | `100` | `1` to `1000` | Maximum documents to return. Values above `1000` are clamped; non-numeric or less than `1` are `400` errors. |
| `offset` | `0` | `>= 0` | Number of documents to skip. Negative or non-numeric values are `400` errors. |
| `format` | `json` | `json` or `ndjson` | `json` returns a single array; `ndjson` streams one compact document object per line (`Content-Type: application/x-ndjson`). Any other value is a `400` error. |

Pagination metadata is reported in the same response headers as
`GET /api/search`: `X-Palspider-Count`, `X-Palspider-Offset`,
`X-Palspider-Limit`, and `X-Palspider-Total`. When `format=ndjson` the headers
are written before the body streams, so `X-Palspider-Count` is the number of
rows the request will emit.

The `ndjson` format is intended for large corpora: each document is encoded and
written to the response as it is visited instead of being collected into a
single array, so clients can consume the export incrementally and the server
does not hold the whole page in memory. Combine it with `offset` to page
through a corpus larger than the `limit` cap.

Each document object uses these fields:

| Field | Type | Meaning |
|---|---|---|
| `id` | int | Local document ID. |
| `url` | string | Canonical page URL. |
| `title` | string | Page title (case preserved). |
| `text` | string | Extracted page text. |
| `linkCount` | int | Number of inbound links discovered so far. |

Example:

```sh
curl 'http://localhost:3000/api/export?limit=2&offset=0'
```

```json
[
  {
    "id": 0,
    "url": "https://nodejs.org/",
    "title": "Node.js",
    "text": "Node.js is a JavaScript runtime built on V8...",
    "linkCount": 0
  },
  {
    "id": 1,
    "url": "https://expressjs.com/",
    "title": "Express.js",
    "text": "Express is a minimal and flexible Node.js web application framework...",
    "linkCount": 0
  }
]
```

Stream the same documents one per line:

```sh
curl 'http://localhost:3000/api/export?format=ndjson&limit=2&offset=0'
```

```json
{"id":0,"url":"https://nodejs.org/","title":"Node.js","text":"Node.js is a JavaScript runtime built on V8...","linkCount":0}
{"id":1,"url":"https://expressjs.com/","title":"Express.js","text":"Express is a minimal and flexible Node.js web application framework...","linkCount":0}
```

### `GET /sitemap.xml`

Streams an XML sitemap of indexed document URLs. Unlike the JSON endpoints this
route responds with `Content-Type: application/xml; charset=utf-8` and is not
part of the `/api/` namespace. Documents are written in ascending document ID
order and streamed as they are visited, so a large index is produced
incrementally rather than buffered into one response string.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>https://nodejs.org/</loc></url>
  <url><loc>https://expressjs.com/</loc></url>
</urlset>
```

Query parameters:

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `host` | unset | any host name | Restricts output to this host and its subdomains, such as `example.com` or `docs.example.com`. Unset means every indexed URL. |
| `limit` | `50000` | `1` to `50000` | Maximum number of URLs written. Values above `50000` are clamped; non-numeric or less than `1` are `400` errors. |

URLs are XML-escaped inside `<loc>` (for example `&` becomes `&amp;`). Because
the body streams, a mid-response write failure is logged rather than converted
into an error status. The `host` filter matches the host exactly or any
subdomain of it, and never matches a host that merely ends with the same
characters (so `nota.com` does not match `?host=a.com`).

The 50,000 URL cap matches the sitemap protocol's per-file limit. To enumerate
a larger corpus, filter by `host` or page through `GET /api/export` instead.

Example:

```sh
curl 'http://localhost:3000/sitemap.xml?host=nodejs.org'
```

### `GET /api/crawl` and `GET /crawl-status`

Crawl queue snapshot. `GET /api/crawl` is an alias for `GET /crawl-status`.

```json
{
  "queueSize": 3,
  "active": 2,
  "crawling": true,
  "visited": 120,
  "documents": 105,
  "terms": 812,
  "paused": false,
  "retrying": 1,
  "retryBudget": 32,
  "hostStats": {
    "example.com": {"requests": 8, "successes": 7, "failures": 1, "lastSeen": "2026-10-28T08:12:05Z"}
  },
  "retryQueues": {"example.com": 1},
  "retries": [
    {"url": "https://example.com/broken", "host": "example.com", "retryAt": "2026-10-28T09:12:05Z", "inSeconds": 3480}
  ],
  "lastDrop": {"host": "example.org", "urls": 12, "at": "2026-10-28T08:15:00Z"},
  "lastUrlDrop": {"url": "https://example.net/docs", "at": "2026-10-28T08:16:00Z"},
  "urlDrops": [
    {"url": "https://example.net/docs", "at": "2026-10-28T08:16:00Z"},
    {"url": "https://example.net/old", "at": "2026-10-28T08:10:00Z"}
  ]
}
```

`queueSize` is the number of URLs waiting on the worker channel, `active` is
the number of workers currently fetching, and `crawling` is true when either
is non-zero. `retrying` counts the URLs parked on a retry window,
`retryBudget` is the per-host cap (zero means unlimited), `retryQueues` maps a
host to the number of retries it currently holds, and `retries` lists those
parked URLs with their retry time. The retry fields are omitted when no URL is
waiting on a retry. `lastDrop` is present when a bulk host drop can still be
undone, with the host, URL count, and RFC 3339 time of the drop. `lastUrlDrop`
holds the URL and RFC 3339 time of the most recent single drop that can still
be undone. `urlDrops` lists up to 100 recent single drops, newest first, so a
particular URL can be restored with `POST /api/crawl/queue/undo/url/select`
or forgotten with a `url` body on `POST /api/crawl/queue/undo/url/discard`.
The whole history can be forgotten at once with
`POST /api/crawl/queue/undo/url/discard/all`.
All of these records are persisted, so the undos survive a restart. A saved
record can also be discarded through `POST /api/crawl/queue/undo/discard` and
`POST /api/crawl/queue/undo/url/discard`.

This is what the web UI polls every three seconds.

### `GET /api/crawl/queue`

Lists the URLs waiting in the crawl frontier, including links parked on a
retry window and seeds that have not been fetched yet. The Frontier dialog in
the web UI shows the same data and lets the operator pick how many frontier
items and recent URL drops each page holds. Those two page sizes are remembered
in the browser.

Query parameters:

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `limit` | `100` | `1` to `1000` | Maximum items returned. Values above `1000` are clamped; non-numeric or less than `1` are `400` errors. |
| `offset` | `0` | `>= 0` | Number of matching items to skip. Negative or non-numeric values are `400` errors. |
| `host` | unset | any host name | Restricts the snapshot to a host and its subdomains, such as `example.com`. Unset means every host. |
| `urlDropHost` | unset | any host name | Restricts the recent single URL drop history to a host and its subdomains. It does not change which frontier items are returned, and `lastUrlDrop` still names the newest drop overall. |
| `urlDropLimit` | `100` | `1` to `100` | Maximum number of drop records returned. Values above `100` are clamped; non-numeric or less than `1` are `400` errors. |
| `urlDropOffset` | `0` | `>= 0` | Number of matching drop records to skip. Negative or non-numeric values are `400` errors. |

```json
{
  "queueSize": 2,
  "total": 2,
  "queued": 1,
  "retrying": 1,
  "offset": 0,
  "limit": 100,
  "hosts": {
    "example.com": {"queued": 1, "retrying": 1}
  },
  "lastDrop": {"host": "example.org", "urls": 12, "at": "2026-10-28T08:15:00Z"},
  "lastUrlDrop": {"url": "https://example.net/docs", "at": "2026-10-28T08:16:00Z"},
  "urlDrops": [
    {"url": "https://example.net/docs", "at": "2026-10-28T08:16:00Z"},
    {"url": "https://example.net/old", "at": "2026-10-28T08:10:00Z"}
  ],
  "urlDropsTotal": 2,
  "urlDropsFilteredTotal": 2,
  "urlDropsOffset": 0,
  "urlDropsLimit": 100,
  "items": [
    {"url": "https://example.com/next", "host": "example.com", "depth": 1, "status": "queued"},
    {"url": "https://example.com/broken", "host": "example.com", "depth": 2, "status": "retrying", "retryAt": "2026-10-28T09:12:05Z", "inSeconds": 3480}
  ]
}
```

Items are sorted by host and then URL so paging is stable. `queueSize` is the
number of URLs on the worker channel, `total` is the number of matching
frontier entries (`queued` plus `retrying`), and `hosts` covers every matching
host even when the returned page is smaller than the frontier. A `retrying`
item also carries `retryAt` (RFC 3339) and `inSeconds`, which counts down to
the retry and is omitted once the window has opened. Items that a worker is
currently fetching are not listed. `lastDrop` describes the most recent
non-empty bulk host drop that can still be undone, while `lastUrlDrop` holds the
most recent single URL drop. `urlDrops` lists one page of the recent single
drops, newest first. `urlDropsTotal` is the size of the full history before any
`urlDropHost` filter, while `urlDropsFilteredTotal` counts the records left
after the filter. `urlDropsOffset` and `urlDropsLimit` report the page actually
returned, with the offset clamped to the end when it runs past the list. The
drop page is independent of the frontier `offset` and `limit`. These total and
page fields are always present; the drop records themselves are omitted when
there is nothing to restore. All of these records are persisted, so they are
still reported after a restart.
Their `at` fields are RFC 3339 times. Use `POST /api/crawl/queue/undo/discard`
or `POST /api/crawl/queue/undo/url/discard` to forget the newest record of either
kind without changing the frontier. The single URL discard also accepts a `url`
body to forget one selected record from the history, and
`POST /api/crawl/queue/undo/url/discard/all` forgets the whole history at once.

Pagination metadata is also reported in the response headers:
`X-Palspider-Count`, `X-Palspider-Offset`, `X-Palspider-Limit`, and
`X-Palspider-Total` for the frontier, and `X-Palspider-URLDrop-Count`,
`X-Palspider-URLDrop-Offset`, `X-Palspider-URLDrop-Limit`, and
`X-Palspider-URLDrop-Total` for the drop history. The drop headers use the
filtered total.

```sh
curl 'http://localhost:3000/api/crawl/queue?host=example.com&limit=20'
curl 'http://localhost:3000/api/crawl/queue?urlDropHost=example.com'
curl 'http://localhost:3000/api/crawl/queue?urlDropHost=example.com&urlDropLimit=10&urlDropOffset=10'
```

### `POST /api/crawl/queue/drop`

Remove one URL from the frontier and skip it. The URL is marked visited, so a
link to the same page is not queued again until `POST /api/crawl/requeue`
resets it. A URL that is waiting on a retry is dropped as well, and its
per-host retry slot is released. The drop is added to the recent single URL
drop history, so `POST /api/crawl/queue/undo/url` restores the newest one and
`POST /api/crawl/queue/undo/url/select` restores a chosen URL. A bulk host drop
does not consume this history.

Request body:

```json
{"url":"https://example.org/docs"}
```

Success (`200 OK`):

```json
{"status":"ok","dropped":true}
```

Errors: `400` with a JSON error object when the body is not valid JSON, the
`url` is empty, or the URL is not currently in the frontier. The same URL may
be dropped only once; use requeue before dropping it again.

### `POST /api/crawl/queue/prioritize`

Move a queued URL to the front of the crawl order, so a free worker picks it
up before the rest of the frontier. The URL stays in the frontier until a
worker claims it, and the ordinary queue entry is discarded when the
prioritized copy is taken. The action also works while the crawler is paused:
the URL keeps its place until the workers resume.

Request body:

```json
{"url":"https://example.org/docs"}
```

Success (`200 OK`):

```json
{"status":"ok","prioritized":true}
```

Errors: `400` with a JSON error object when the body is not valid JSON, the
`url` is empty, the URL is not queued, the URL is waiting on a retry window, or
the priority queue is full. Use `POST /api/crawl/requeue` when a retry should
skip its remaining wait.

### `POST /api/crawl/queue/host/drop`

Remove every URL that belongs to one host and its subdomains from the frontier
and skip them. Each URL is marked visited, so links to those pages are not
queued again until `POST /api/crawl/requeue` resets them. Retrying URLs are
dropped as well, and their per-host retry slots are released. The action is
safe to repeat: a host with nothing queued returns `dropped: 0`. A non-empty
drop is remembered as the last batch, so `POST /api/crawl/queue/undo` can put
those URLs back without requeueing them one by one.

Request body:

```json
{"host":"example.com"}
```

Success (`200 OK`):

```json
{"status":"ok","host":"example.com","dropped":12}
```

The host is lowercased and leading or trailing dots are removed before it is
matched. `www.example.com` and `docs.example.com` are included when
`example.com` is given. Errors: `400` with a JSON error object when the body is
not valid JSON, the `host` is empty, or the host includes a scheme, path, or
whitespace.

### `POST /api/crawl/queue/host/prioritize`

Move every queued URL for one host and its subdomains to the front of the
crawl order. URLs waiting on a retry window are left alone, because that wait
belongs to the host's politeness budget; use `POST /api/crawl/requeue` when a
retry should skip the remaining wait. The URLs stay in the frontier until a
worker claims them, and the ordinary queue entries are discarded as the
prioritized copies are taken. The action also works while the crawler is
paused.

Request body:

```json
{"host":"example.com"}
```

Success (`200 OK`):

```json
{"status":"ok","host":"example.com","prioritized":12}
```

`prioritized` is the number of URLs moved to the front. It can be lower than
the host backlog when the priority queue is full, and it is `0` when the host
has no queued URLs or every entry is retrying. Errors are the same as for the
bulk drop.

### `POST /api/crawl/queue/undo`

Restore the URLs removed by the most recent non-empty bulk host drop. The
endpoint takes no body. Each URL is removed from the visited set and put back
on the frontier at its previous depth. A URL that was waiting on a retry keeps
the remaining part of its window and its attempt count, so a host that is still
down is not hit early. URLs that are already back in the frontier are left
alone, which means a link discovery that ran between the drop and the undo is
not duplicated.

Success (`200 OK`):

```json
{"status":"ok","host":"example.com","restored":12}
```

`restored` is the number of URLs put back on the frontier. It can be `0` when
every URL in the batch was already queued again in the meantime; the batch is
still consumed and the request succeeds. A batch can be undone once. A second
undo, or an undo after `POST /api/crawl/clear`, returns `400` with
`{"error":"no dropped batch to restore"}`. The batch is stored in the database,
so it survives a restart and the undo still works after the process comes back
up.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo
```

### `POST /api/crawl/queue/undo/discard`

Forget the remembered bulk drop so it can no longer be undone. The endpoint
takes no body and leaves the frontier untouched. The URLs from the drop stay
visited and skipped, so a later link to one of them does not queue it again.
Use `POST /api/crawl/requeue` or `POST /api/crawl/clear` when those URLs should
be crawled again.

Success (`200 OK`):

```json
{"status":"ok","discarded":true}
```

With no batch to discard the response is `400` with
`{"error":"no dropped batch to discard"}`. The saved batch is removed from the
database as well, so a restart does not bring it back.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/discard
```

### `POST /api/crawl/queue/undo/url`

Restore the URL removed by the most recent `POST /api/crawl/queue/drop`. The
endpoint takes no body. The URL is removed from the visited set and put back on
the frontier at its previous depth. A URL that was waiting on a retry keeps the
remaining part of its window and its attempt count, so a host that is still
down is not hit early. Older single drops stay in the history for
`POST /api/crawl/queue/undo/url/select`. A bulk drop is tracked separately and
is not affected by this endpoint.

Success (`200 OK`):

```json
{"status":"ok","url":"https://example.org/docs","restored":true}
```

`restored` is `false` when the URL was already queued again in the meantime; the
request still succeeds and that saved drop is consumed. Other drops in the
history are left alone. With no single drop to restore the response is `400`
with `{"error":"no dropped URL to restore"}`. The history is stored in the
database, so an undo still works after a restart.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/url
```

### `POST /api/crawl/queue/undo/url/select`

Restore a chosen URL from the recent single drop history instead of only the
newest one. The request body follows the same shape as `POST /api/crawl/queue/drop`.
The URL is normalized the same way the crawler normalizes seeds, so scheme and
host case, default ports, trailing slashes, fragments, and tracking parameters
do not have to match exactly. A retrying URL keeps its remaining window and
attempt count. Only the selected record is consumed; other drops remain
available.

Request body:

```json
{"url":"https://example.net/old"}
```

Success (`200 OK`):

```json
{"status":"ok","url":"https://example.net/old","restored":true}
```

`restored` is `false` when the URL was already queued again or the worker queue
was full. In the full queue case the drop stays in the history, so the request
can be retried. An unknown URL returns `400` with
`{"error":"dropped URL not found"}`. An empty `url`, a missing `url`, and an
invalid JSON body are also `400` errors.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/url/select \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.net/old"}'
```

### `POST /api/crawl/queue/undo/url/discard`

Forget a single URL drop so it can no longer be undone. With no body the newest
record is forgotten and older entries in the history are left alone. Send a
`url` body to forget that selected record instead; the other drops remain
available for undo. The URL is normalized the same way as the other frontier
actions. Either form leaves the frontier untouched. The URL stays visited and
skipped, so a later link to it does not queue it again. Use
`POST /api/crawl/requeue` or `POST /api/crawl/clear` when it should be crawled
again.

Optional request body for a selected record:

```json
{"url":"https://example.net/old"}
```

Success (`200 OK`):

```json
{"status":"ok","discarded":true}
```

A selected discard also reports the normalized URL:

```json
{"status":"ok","url":"https://example.net/old","discarded":true}
```

With no drop to discard the response is `400` with
`{"error":"no dropped URL to discard"}`. An unknown selected URL returns `400`
with `{"error":"dropped URL not found"}`, and an empty `url` or invalid JSON
body is also a `400` error. The saved record is removed from the database as
well, so a restart does not bring it back.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/url/discard
curl -X POST http://localhost:3000/api/crawl/queue/undo/url/discard \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.net/old"}'
```

### `POST /api/crawl/queue/undo/url/discard/all`

Forget every record in the recent single URL drop history without changing the
frontier. This is the bulk form of `POST /api/crawl/queue/undo/url/discard` for
the case where none of the remembered drops are worth restoring. The endpoint
takes no body. The dropped URLs stay visited and skipped, so a later link to
one of them does not queue it again. Use `POST /api/crawl/requeue` or
`POST /api/crawl/clear` when those URLs should be crawled again.

Success (`200 OK`):

```json
{"status":"ok","discarded":12}
```

`discarded` is the number of history records that were removed. With no drops
to discard the response is `400` with
`{"error":"no dropped URLs to discard"}`. The saved history is removed from the
database as well, so a restart does not bring it back. The URLs in the frontier
and the separate bulk drop record are left untouched.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/url/discard/all
```

### `POST /api/crawl/queue/undo/url/all`

Restore every URL in the recent single URL drop history. This is the bulk form
of `POST /api/crawl/queue/undo/url/select` for the case where the whole history
should come back. The endpoint takes no body.

Success (`200 OK`):

```json
{"status":"ok","restored":3,"total":4}
```

`restored` is the number of URLs put back on the frontier. `total` is the
number of records that were in the history. Records that were already pending
again are removed from the history and are not counted as restored. If the
queue is full, the entries that could not be requeued stay in the history so
the action can be retried.

With no drops to restore the response is `400` with
`{"error":"no dropped URLs to restore"}`.

```sh
curl -X POST http://localhost:3000/api/crawl/queue/undo/url/all
```

### `POST /api/crawl`

Seed a URL into the crawl frontier. Queues asynchronously; the crawler
workers pick it up on their own schedule.

Request body:

```json
{"url": "https://example.org/docs"}
```

The URL must be absolute with an `http` or `https` scheme and a non-empty
host. It is normalized (scheme and host lowercased, default ports stripped,
trailing slash removed, fragment dropped, tracking parameters such as
`utm_source` and `fbclid` removed) before being queued.

Success (`202 Accepted`):

```json
{
  "status": "accepted",
  "url": "https://example.org/docs"
}
```

`url` is the normalized form. Errors: `400` with a JSON error object when the
body is not valid JSON or the URL is not acceptable.

Note: like the web form, this endpoint respects the crawler's private-address
guard. Seeding a loopback or link-local URL succeeds (it is queued) but the
worker logs `blocked address` and skips it unless `PALSPIDER_ALLOW_PRIVATE=1`.
Seeding also applies the host policy up front: a host outside
`PALSPIDER_ALLOWLIST` or inside `PALSPIDER_DENYLIST` is rejected with a `400`,
and paths that `robots.txt` disallows are skipped by the worker and logged
instead of retried (set `PALSPIDER_ALLOW_ROBOTS=0` to ignore robots rules).
When an `Allow` and a `Disallow` rule both match a path, the longer and
therefore more specific rule wins, with `Allow` winning a tie, so a site can
disallow a whole directory while still opening one page inside it.

A `Crawl-delay` in the same file is honored as well. When a site asks for a
longer pause than the built in 200 ms per-host limiter, the crawler waits
that long between two requests to the same host. Fractional seconds are
accepted, and the wait is capped at five minutes so one site cannot stall a
crawl.

A page that fails with a transient error, such as a network fault, a timeout,
a `5xx`, a `408`, or a `429`, is queued again and fetched once more after
`PALSPIDER_RETRY_DELAY` seconds (default `3600`). The wait doubles with every
attempt and the crawler gives up after three attempts. Every wait also drifts
by up to a tenth of the window in either direction, so a group of workers that
failed on the same host does not come back to it all at once. Failures that
would look the same on a second attempt, such as a refused host, an excluded
path, or a `404`, are dropped right away.

The crawl exclusion rules apply to seeds as well. A URL on a path listed in
`PALSPIDER_EXCLUDE_PATHS` (defaults to `/search, /login`), with more query
parameters than `PALSPIDER_MAX_QUERY_PARAMS` (default `8`), or with a query
string longer than `PALSPIDER_MAX_QUERY_LENGTH` bytes (default `1024`) is
rejected with a `400`, and the error message names the rule that matched.
Discovered links that hit the same rules are counted for in-degree and then
dropped from the queue, so the crawler does not spend requests on them.

`PALSPIDER_HOST_EXCLUDE_PATHS` narrows the same path rules to individual
sites instead of changing the global list. Entries are `host pattern:path, path`
groups separated by semicolons, for example
`example.com:/search, /login; forum.example.org:/thread`. A pattern matches the
host and its subdomains the same way `PALSPIDER_ALLOWLIST` patterns do, and a
matching seed is rejected with a `400` just like a global exclusion.

Two further budgets shape the frontier without rejecting the seed itself.
`PALSPIDER_MAX_LINKS_PER_PAGE` (default unset, meaning unlimited) caps how many
links are followed from a single page, and `PALSPIDER_MAX_PAGES_PER_HOST`
(default unset, meaning unlimited) caps how many indexed pages one host may
contribute and persists across restarts. Links outside either budget are still counted for in-degree but are
not queued. The full list of variables is in the README.

### `POST /api/crawl/pause` and `POST /api/crawl/resume`

Stop and start the workers. A paused crawler keeps accepting seeds and keeps
discovering links, but no worker picks a URL up. Both endpoints take no body
and answer `200`:

```json
{"status":"ok","paused":true}
```

The paused flag is also reported by `GET /api/status` as `paused`.

### `POST /api/crawl/clear`

Drop everything that is waiting to be crawled and forget the URLs that were
dropped, so a later seed or link can pick them up again. Retries that are
waiting on their window are dropped as well, so the queue does not fill up
again on its own once those windows open. The endpoint takes no body and
answers `200`:

```json
{"status":"ok","queueSize":0}
```

### `POST /api/crawl/requeue`

Crawl one URL again, even if it was crawled before. The retry budget of that
URL is reset, so it gets the full set of attempts again.

Request body:

```json
{"url":"https://example.org/docs"}
```

Success (`202 Accepted`):

```json
{"status":"accepted","url":"https://example.org/docs"}
```

`url` is the normalized form. Errors: `400` with a JSON error object when the
body is not valid JSON, the `url` is empty, or the URL could not be queued.

### `GET /api/suggest` and `GET /suggest`

Autocomplete. Returns a JSON array of suggestion strings, case-insensitive.
There are three kinds of suggestion, all ranked by frequency and returned
together in one list:

- **Term completions** - vocabulary terms that begin with the typed token,
  most common first.
- **Phrase completions** - when more than one word has been typed, only
  documents that already contain every preceding word contribute, so
  `search eng` suggests `search engine` rather than an unrelated `engine`
  document.
- **Domain hints** - host names from indexed URLs that begin with the typed
  token.

Term and domain hints are answered from prefix tries maintained over the
vocabulary and over the indexed host names, so a request walks only the entries
that match the typed prefix.

Query parameters:

| Parameter | Default | Range | Meaning |
|---|---|---|---|
| `q` | (required) | - | Term prefix. Missing or empty `q` returns `[]` (not an error). |
| `limit` | `5` | `1` to `20` | Maximum suggestions. Non-numeric or less than `1` is a `400` error; values above `20` are clamped. |

Example:

```sh
curl 'http://localhost:3000/api/suggest?q=search%20eng&limit=3'
```

```json
["search engine", "search engines", "search engine optimization"]
```

### `GET /api/peers`

List registered peers.

```json
[
  {
    "url": "http://192.168.1.5:3000",
    "status": "connected",
    "lastSeen": "2026-10-06T08:12:05Z"
  }
]
```

Field meanings:

| Field | Type | Meaning |
|---|---|---|
| `url` | string | Peer's base URL (`scheme://host[:port]`). |
| `status` | string | `connected` after a successful exchange, `unreachable` after a failure. |
| `lastSeen` | string | RFC 3339 timestamp of the last exchange. May be omitted. |

### `POST /api/peers`

Validate and register a peer. The candidate is verified by fetching
`<peer>/api/status` and requiring an HTTP 200 with `"app":"palspider"` in the
body. Peer URLs must use `http` or `https`.

Request body:

```json
{"url": "http://192.168.1.5:3000"}
```

Success (`200`):

```json
{"status": "ok"}
```

Errors: `400` with a JSON error object for an empty URL, a non-http(s)
scheme, or a peer that fails validation (including unreachable candidates).

Adding a peer triggers an asynchronous gossip exchange with it. See
"Peer mesh" in the README.

### `DELETE /api/peers`

Remove a peer. Matching uses the same normalization as `POST /api/peers`
(`scheme://host[:port]`), so trailing paths and trailing slashes are ignored.

Request body:

```json
{"url": "http://192.168.1.5:3000"}
```

Success (`200`):

```json
{"status": "ok", "removed": true}
```

`removed` is `true` when a peer was actually removed, `false` when it was not
registered. An empty URL is a `400` error.

### `GET /api/peers/gossip`

Returns the peer list (same shape as `GET /api/peers`). Used by the gossip
protocol so one peer's known mesh can be shared with the others. It is a read
endpoint and is intentionally open even when basic auth is configured.

## Authentication

Optional. Set the environment variable before starting Palspider:

```sh
PALSPIDER_AUTH=alice:s3cret ./palspider
```

- `GET` and `HEAD` requests are never challenged, so the web UI, health
  checks, and the peer mesh keep working without credentials.
- `POST` and `DELETE` requests (the only endpoints that change state) must
  include correct Basic credentials, otherwise `401` with a
  `WWW-Authenticate: Basic realm="palspider"` header.

Example:

```sh
curl -u alice:s3cret -X POST http://localhost:3000/api/peers \
  -d '{"url":"http://192.168.1.6:3000"}'
```

Rationale: this is a hardening layer against drive-by CSRF-style mutations
from other sites. It is not TLS; run Palspider behind HTTPS (reverse proxy or
SSH tunnel) if credentials travel over the network.

## Cross-origin access (CORS)

Read-only JSON endpoints set `Access-Control-Allow-Origin: *`:

- All `GET` and `HEAD` `/api/*` routes
- `GET /suggest`
- `GET /crawl-status`

Mutating requests (`POST`/`DELETE`) never send a CORS header, and no
`Access-Control-Allow-Credentials`, methods, or headers are advertised. This
keeps cross-origin callers to reads only, matching the CSRF posture above.

## Errors

Every error response is JSON with exactly one field:

```json
{"error": "query required"}
```

Messages are stable enough to match on, but treat them as human-readable. The
status code is the contract; the message may change.

## Versioning

The API is versioned by its own `version` field in `/api/health` and
`/api/status` rather than by URL prefix. Breaking changes will bump the
version reported there. New additive fields and endpoints do not.

## Peer mesh integration

Two endpoints exist specifically to let Palspider instances interoperate:

- `GET /api/status` - used by `POST /api/peers` to validate a candidate
  (`"app":"palspider"` check).
- `GET /api/peers/gossip` - returns the known mesh for propagation.
- `GET /api/search` - used by fan-out search. Peers call it without `remote=1`
  so a search request never loops back through the mesh.

Any Palspider node can therefore be both a web UI and a fan-out target for
other nodes.