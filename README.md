# hn-digest

A self-hosted tech news reader that writes for you. It follows Hacker News,
Lobsters, Hugging Face papers, GitHub Trending, Lemmy and ~70 hand-picked
blogs and feeds, reads every linked article (and its discussion), summarizes
it with an LLM, and posts a few **reports a day** to a Telegram channel: one
list sorted into sections by topic, with the main idea of each story.

- **Reports, not spam.** New stories are summarized as they come and queued;
  at each `REPORT_AT` time one post lists them, sorted by an LLM into
  sections (AI, research, science, development, infrastructure, hardware,
  DIY, security, privacy & censorship, releases, longreads, games & retro,
  industry). Empty sections are left out.
- **One event, one item.** The same article from several sources is merged
  by URL; different articles about the same news (a vendor's post and a
  newspaper's, a paper and its reviews) are folded under one item and marked
  🔥, which also ranks them first.
- **A site** with every story's full summary, tag filter and search, and the
  archive (`SITE_BASE_URL`; works with Telegram Instant View).
- **Deep dives.** A button under each report item (and on the site) orders a
  long article about one story: the article, the discussion, web research
  and a fact-checking pass. Capped per day.
- **Podcast** (optional). Two hosts talk through each report or deep dive,
  posted as an audio reply. Needs your own TTS server.
- **Any LLM.** Anthropic natively, or any OpenAI-compatible endpoint: OpenAI,
  Gemini, xAI, DeepSeek, Mistral, Groq, Together, Fireworks, OpenRouter,
  Nebius, Cerebras, or a local Ollama / vLLM / LM Studio.

The writing language is configurable (`SUMMARY_LANGUAGE`), but the report
headings, the site and the podcast are in Russian for now.

## Quick start (docker compose)

You need Docker, a [Tavily](https://tavily.com) key (it reads the articles),
a Telegram bot from [@BotFather](https://t.me/BotFather) that is an admin of
your channel, and an LLM.

```bash
git clone https://github.com/siriusfreak/hackernews-summarizator.git
cd hackernews-summarizator
cp .env.example .env
# fill in TAVILY_API_KEY, TELEGRAM_TOKEN, TELEGRAM_CHAT_ID and an LLM block
docker compose up -d --build
docker compose logs -f summarizator
```

The site is on <http://localhost:8080>. Stories appear there within minutes;
the first report goes out at the next `REPORT_AT` time.

`TELEGRAM_CHAT_ID` should be the channel's numeric id (`-100…`): the deep
dive buttons and the bot need it. `@channelname` works for posting only.

## Choosing a model

Copy one block from [`deploy/providers/`](deploy/providers) into `.env`. Each
file names models checked against the provider's docs (December 2026) and
the effort values they accept.

| Setting | Meaning |
|---|---|
| `LLM_PROVIDER` | `anthropic`, a preset below, or `openai-compatible` |
| `LLM_API_KEY` | the provider's key (not needed for local servers) |
| `LLM_BASE_URL` | overrides the preset's endpoint; required for `openai-compatible` |
| `LLM_MODEL` | the model that writes: summaries, reports, deep dives, podcast scripts. High volume: pick a cheap, fast one with **tool calling** |
| `LLM_JUDGE_MODEL` | the model that checks facts in what was written (default `LLM_MODEL`) |
| `LLM_FALLBACK_MODEL` | takes over on errors, refusals and empty answers (`""` = none) |
| `LLM_EFFORT` | Claude's `effort`, or `reasoning_effort` on other providers; empty = not sent |
| `LLM_JUDGE_EFFORT`, `LLM_FALLBACK_EFFORT` | per-model effort when the models of one provider accept different values |
| `LLM_MAX_TOKENS_FIELD` | `max_tokens` or `max_completion_tokens` (OpenAI's preset uses the latter) |
| `MODEL_MAX_TOKENS` | the completion budget per call (16000) |

Presets and their endpoints:

| `LLM_PROVIDER` | Endpoint |
|---|---|
| `anthropic` | Anthropic Messages API |
| `openai` | `https://api.openai.com/v1` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` |
| `xai` | `https://api.x.ai/v1` |
| `deepseek` | `https://api.deepseek.com` |
| `mistral` | `https://api.mistral.ai/v1` |
| `groq` | `https://api.groq.com/openai/v1` |
| `together` | `https://api.together.xyz/v1` |
| `fireworks` | `https://api.fireworks.ai/inference/v1` |
| `openrouter` | `https://openrouter.ai/api/v1` |
| `nebius` | `https://api.tokenfactory.nebius.com/v1` |
| `cerebras` | `https://api.cerebras.ai/v1` |
| `ollama` | `http://localhost:11434/v1` (`docker compose --profile ollama up -d` runs one) |
| `vllm` | `http://localhost:8000/v1` |
| `lmstudio` | `http://localhost:1234/v1` |

The older Anthropic-only settings still work without `LLM_PROVIDER`:
`ANTHROPIC_API_KEY`, `CLAUDE_MODEL`, `CLAUDE_JUDGE_MODEL`,
`CLAUDE_FALLBACK_MODEL`, `CLAUDE_EFFORT`.

The writer must support **tool calling** on Chat Completions: it reads pages,
searches the web and opens GitHub repositories while summarizing. A rough
cost guide: a story is one writer run with up to `MAX_TOOL_CALLS` (12) tool
calls and one judge call; a report adds one call; a deep dive is about
twenty.

## Sources

`SOURCES` picks the groups (default `hackernews` alone):

| Group | What | Settings |
|---|---|---|
| `hackernews` | Stories of the last day with `HN_MIN_POINTS` points (Algolia), or the top `TOP_N` of the front page when 0 | `HN_MIN_POINTS`, `TOP_N` |
| `lobsters` | lobste.rs hottest; its comment pages are never fed to the model | `LOBSTERS_MIN_SCORE` (25) |
| `hfpapers` | Hugging Face Daily Papers | `HF_MIN_UPVOTES` (30) |
| `lemmy` | Lemmy communities (selfhosted, LocalLLaMA, homeassistant) | `LEMMY_COMMUNITIES`, `LEMMY_INSTANCE` |
| `net4people` | net4people/bbs, the censorship researchers' forum | `GITHUB_TOKEN` optional |
| `ghtrending` | github.com/trending, all languages and per language | `GH_TRENDING=all:300,go:30,…` (stars of the day per page) |
| `feeds` | ~70 RSS/Atom feeds: personal blogs, engineering blogs, releases (x.y.0 only), security, Russian sources | `FEEDS_FILE` replaces the list |

The feed list is [`internal/source/feed/feeds.json`](internal/source/feed/feeds.json):
each feed has a section, a poll interval, a maximum age, items per poll and
include/exclude patterns on the title. `FEEDS_FILE=/path/feeds.json` (mount
it into the container) replaces it.

`FETCH_INTERVAL` (default `1h`, `5m` is fine) is how often the sources are
asked; each source also has its own minimum interval.

## Posting

| Setting | Meaning |
|---|---|
| `REPORT_AT` | `HH:MM,…` in `DIGEST_TZ`: the report times. Unset = a post per story as it comes |
| `DIGEST_ENABLED`, `DIGEST_AT` | the long daily digest article (default on, 06:00 and 20:00) |
| `DIGEST_TZ` | time zone of both schedules (`Europe/Berlin`) |
| `SUMMARY_LANGUAGE` | `Russian` by default |
| `SITE_BASE_URL` | the public address of the site, used in every link |
| `TELEGRAM_IV_RHASH` | your [Instant View](https://instantview.telegram.org) template's hash: links then open in Instant View |
| `RESEARCH_ENABLED` | deep dive buttons; `RESEARCH_DAILY_LIMIT` (10), `RESEARCH_USER_DAILY_LIMIT` (3), `RESEARCH_SITE_DAILY_LIMIT` (4) |

Posting a link into the channel's discussion chat makes the bot summarize it
there.

## Podcast (optional)

With `PODCAST_ENABLED=true` every report, deep dive and digest gets an
episode: an LLM writes a two-host script, a judge checks it against the
source, and a Qwen3-TTS server reads it; `ffmpeg` (in the image) mixes the
MP3, posted as a reply and served from `/podcasts/`.

You need a [Qwen3-TTS](https://github.com/QwenLM/Qwen3-TTS) server with an
OpenAI-compatible `/audio/speech` (for example vLLM-Omni):

| Setting | Meaning |
|---|---|
| `TTS_BASE_URL` | the server, e.g. `http://host.docker.internal:8000/v1` |
| `TTS_PROFILE` | `ru`: a Russian Qwen3-TTS 1.7B Base that clones voices (host B speaks with the bundled public-domain reference `ruls-2826`); `de`: Qwen3-TTS 0.6B CustomVoice with built-in speakers |
| `PODCAST_VOICES` | the two voices: server voices, or `ref:<name>` for a bundled reference |
| `PODCAST_HOSTS`, `PODCAST_SHOW_NAME` | names the hosts say |
| `WHISPER_BASE_URL`, `WHISPER_MODEL` | optional OpenAI-compatible `/audio/transcriptions` (e.g. speaches): every line is listened to and re-rendered if garbled |
| `REPORT_PODCAST` | `false` keeps reports without episodes |

The `ru` profile was tuned on a Qwen3-TTS server behind a small proxy that
adds stress marks (RUAccent) to the text; that proxy is not part of this
repository, and without it Russian stress will be worse.

## Development

You need Go 1.27.4 or later and Node.js 22 or later (for the site).

```bash
make test                 # go test ./...
docker compose up -d postgres
DATABASE_URL=postgres://summarizator:summarizator@localhost:5432/summarizator?sslmode=disable \
  go run ./cmd/summarizator   # with the rest of .env exported
cd web && npm ci && npm run dev   # the site, against the API on :8080
```

Postgres store tests run against a throwaway database when
`PODCAST_PG_URL` points at a server:

```bash
docker run -d --rm -p 55433:5432 -e POSTGRES_PASSWORD=postgres postgres:16-alpine
PODCAST_PG_URL=postgres://postgres:postgres@localhost:55433/postgres?sslmode=disable go test ./internal/store/...
```

Tests named `Live`/`E2E` call real APIs and are skipped unless their
environment variables are set (see each test's comment).

`cmd/digestdry` writes a digest or a deep dive without posting;
`cmd/podcastdry` renders an episode to local files.

Layout: `cmd/summarizator` (the service), `internal/source/*` (sources),
`internal/summarizer/agent` (the tool-using summarizer), `internal/report`
(reports: sections, merging, ranking), `internal/digest` (digests and deep
dives), `internal/podcast` (script, judge, TTS rendering),
`internal/model/{claude,openaicompat}` (LLM clients), `internal/store/postgres`,
`internal/web` + `web/` (the site, React, embedded into the binary).

## Limitations

- Tavily is the only page reader and web search; a key is required.
- One process; two replicas are safe (claims in Postgres) but do the same work.
- The report headings, the site and the podcast are Russian.

## Contributing

Read [AGENTS.md](AGENTS.md) before you change the code: it has the layout,
the commands and the rules. Write comments, commit messages and documentation
in ASD-STE100 Simplified Technical English.

## License

[MIT](LICENSE)
