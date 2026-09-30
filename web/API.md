# API contract (backend → frontend)

Base URL: same origin, prefix `/api`. All responses JSON, UTF-8. Times are RFC3339 strings.

### GET /api/digests?limit=20&offset=0
Only daily digests: story deep dives (see below) are not part of the archive.
```json
{ "items": [ { "id": 12, "slug": "2026-08-01-vecher", "title": "…", "publishedAt": "2026-08-01T18:00:00Z",
               "periodStart": "…", "periodEnd": "…", "preview": "первые ~240 символов вступления" } ],
  "total": 57 }
```

### GET /api/digests/{slug}
```json
{ "id": 12, "slug": "…", "kind": "daily", "title": "…", "publishedAt": "…", "periodStart": "…", "periodEnd": "…",
  "article": "вступление\n\n## Заголовок секции\n\nабзац\nабзац\n\n## Ещё секция\n\n…",
  "sources": [ { "title": "…", "url": "https://…" } ],
  "prev": { "slug": "…", "title": "…" },
  "next": null,
  "podcast": { "url": "/podcasts/hn-digest-2026-08-01-vecher.mp3", "durationSec": 812, "sizeBytes": 6512345 },
  "story": null }
```
`article` is plain text, NOT markdown: lines starting with `## ` are section headings, lines
starting with `- ` are bullets, blank line separates paragraphs. Render accordingly.
`prev` is the older digest, `next` the newer one; either may be `null`.
`podcast` is the audio version of the digest (a two-host dialogue), or `null` while it is not
rendered yet, when rendering failed, or when the file is not on the server. The key is always
present. `url` is a same-origin path to the MP3 (see `GET /podcasts/{file}`); `durationSec` and
`sizeBytes` are for display ("13 мин", "6,2 МБ"). A podcast lookup failure never fails this
request: the digest comes back with `"podcast": null`.

`kind` is `"daily"` (the review of the day) or `"story"` (a deep dive into one story, ordered
with the research button — see `POST /api/stories/{source}/{externalId}/research`; its slug
looks like `story-hackernews-49126765`). A deep dive has the same `article`/`sources`/`podcast`
fields, `prev` and `next` are always `null` (it is not part of the daily sequence), and `story`
names the story it is about:
```json
"story": { "source": "hackernews", "externalId": "49126765", "title": "…" }
```
`story` is `null` for a daily digest. Its `title` is `""` when the story could not be read; the
`source`/`externalId` link still works.

### GET /podcasts/{file}
The episode MP3 (44.1 kHz mono, ~64 kbit/s, ID3 tags + cover art). Not under `/api`: it is a
file, linked from `podcast.url` and used directly as `<audio src>` / download link.
- `Content-Type: audio/mpeg`, `Cache-Control: public, max-age=86400`, `Last-Modified`.
- Supports `Range` (`206 Partial Content`) and `HEAD`, so players can seek.
- `file` must match `^[a-z0-9][a-z0-9-]*\.mp3$` (e.g. `hn-digest-2026-08-01-vecher.mp3`);
  any other name, a missing file, or a deeper path under `/podcasts/` is a plain `404`
  (never the SPA page).

### GET /api/stories?limit=20&offset=0&tag=Go&q=подстрока
```json
{ "items": [ { "id": "hackernews:49126765", "source": "hackernews", "externalId": "49126765",
               "title": "…", "articleUrl": "https://…", "discussUrl": "https://…",
               "tldr": "одно предложение", "summary": "полный текст…",
               "tags": ["Go", "PostgreSQL"], "score": 412, "numComments": 210,
               "publishedAt": "…" } ],
  "total": 6354 }
```
`tag` and `q` are optional filters. `q` matches title or summary, case-insensitive.

### GET /api/stories/{source}/{externalId}
Single story object, same shape as an item above, plus the state of its deep dive:
```json
{ "id": "hackernews:49126765", "…": "…",
  "research": { "status": "running", "digestSlug": "", "requestedAt": "2026-09-30T10:00:00Z" },
  "researchEnabled": true }
```
`research` is `null` when no deep dive was ordered (or when its lookup failed — the story is
still served). A request is never deleted, so a `null` while polling a queued or running one
is a failed lookup: keep the last state and poll on. `status` is `queued` → `running` → `done`
(then `digestSlug` is the article: `/digests/{digestSlug}`), or `failed` once the attempts are
used up. `done` with an empty `digestSlug` means the article was deleted: offer to order it
again (the POST queues it anew). `researchEnabled` is `false` when the server has the feature
off: hide the order button (a POST would answer 503); a request still `queued` or `running`
then waits for the feature to come back, so do not promise it or poll for it.
The list endpoint above carries neither field.

### POST /api/stories/{source}/{externalId}/research
Orders a deep dive (article + podcast) of the story; no request body. It only records the
request — the research takes 10–15 minutes; poll `GET /api/stories/{source}/{externalId}`
(every 20 s is plenty) until `research.status` is `done` or `failed`. One deep dive per story:
ordering again reports the existing one. A `failed` one is re-queued when ordered an hour or
more after it failed, and a `done` one whose article was deleted is re-queued at once.
Orders from the site have a daily cap of their own (`RESEARCH_SITE_DAILY_LIMIT`, 4 in any
24 h by default) inside the global one, so they cannot spend the budget of the channel's
button. A browser request sent from another site's page (`Sec-Fetch-Site` other than
`same-origin`, or an `Origin` that is not the site's) is refused.
- `202 Accepted` — queued now: `{ "research": { "status": "queued", "digestSlug": "", "requestedAt": "…" } }`
- `200 OK` — it already exists (queued, running, done or failed), same body with its state.
- `429` — the daily cap for deep dives is reached: `{ "error": "На сегодня лимит разборов исчерпан — попробуйте завтра." }`
- `403` — sent from another site's page: `{ "error": "Разбор заказывается со страницы материала." }`
- `404` — no such story. `503` — the feature is off. `500` — the request could not be recorded.
- Any other method: `405` with `Allow: POST`.
Error messages are sentences meant for display.

### GET /api/tags?limit=40
```json
{ "items": [ { "tag": "AI", "count": 412 } ] }
```

Errors: non-2xx with `{ "error": "message" }`.
