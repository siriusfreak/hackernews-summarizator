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
  "next": null }
```
`article` is plain text, NOT markdown: lines starting with `## ` are section headings, lines
starting with `- ` are bullets, blank line separates paragraphs. Render accordingly.
`prev` is the older digest, `next` the newer one; either may be `null`.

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
