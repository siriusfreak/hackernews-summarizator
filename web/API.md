# API contract (backend → frontend)

Base URL: same origin, prefix `/api`. All responses JSON, UTF-8. Times are RFC3339 strings.

### GET /api/digests?limit=20&offset=0
```json
{ "items": [ { "id": 12, "slug": "2026-08-01-vecher", "title": "…", "publishedAt": "2026-08-01T18:00:00Z",
               "periodStart": "…", "periodEnd": "…", "preview": "первые ~240 символов вступления" } ],
  "total": 57 }
```

### GET /api/digests/{slug}
```json
{ "id": 12, "slug": "…", "title": "…", "publishedAt": "…", "periodStart": "…", "periodEnd": "…",
  "article": "вступление\n\n## Заголовок секции\n\nабзац\nабзац\n\n## Ещё секция\n\n…",
  "sources": [ { "title": "…", "url": "https://…" } ],
  "prev": { "slug": "…", "title": "…" },
  "next": null,
  "podcast": { "url": "/podcasts/hn-digest-2026-08-01-vecher.mp3", "durationSec": 812, "sizeBytes": 6512345 } }
```
`article` is plain text, NOT markdown: lines starting with `## ` are section headings, lines
starting with `- ` are bullets, blank line separates paragraphs. Render accordingly.
`prev` is the older digest, `next` the newer one; either may be `null`.
`podcast` is the audio version of the digest (a two-host dialogue), or `null` while it is not
rendered yet, when rendering failed, or when the file is not on the server. The key is always
present. `url` is a same-origin path to the MP3 (see `GET /podcasts/{file}`); `durationSec` and
`sizeBytes` are for display ("13 мин", "6,2 МБ"). A podcast lookup failure never fails this
request: the digest comes back with `"podcast": null`.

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
Single story object, same shape as an item above.

### GET /api/tags?limit=40
```json
{ "items": [ { "tag": "AI", "count": 412 } ] }
```

Errors: non-2xx with `{ "error": "message" }`.
