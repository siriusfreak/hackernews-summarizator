# AGENTS.md

Instructions for people and coding agents who change this repository.
Read [README.md](README.md) first: it tells what the service does and how to
run it.

## Language of comments and descriptions: Simplified Technical English

Write all new and changed text in English as specified by
**ASD-STE100 Simplified Technical English (STE)**. This applies to:

- code comments and doc comments,
- commit messages and pull request descriptions,
- README, AGENTS.md and other documentation,
- log messages and error messages,
- descriptions in configuration examples.

Text that users of the Telegram channel and the site see (posts, the site UI,
prompts that make Russian text) is not in the scope of this rule.

The main STE rules:

- Use short sentences: 20 words or fewer in a procedure, 25 words or fewer
  in a description.
- Write one instruction in one sentence. Write one topic in one paragraph.
- Use the active voice: "The worker sends the episode", not "The episode is
  sent".
- Use the simple tenses: present, past, future.
- Write instructions in the imperative: "Set `LLM_MODEL`".
- Use one word for one meaning, and use the same word each time. Do not use
  synonyms for a thing that you already named.
- Use the words with their usual meaning. Do not use slang or idioms.
- Do not use "-ing" forms as nouns or adjectives when another form is
  possible.
- Use articles ("a", "the") and do not leave out words to make text shorter.
- Write noun clusters of three words or fewer.
- Put a warning or a caution before the instruction that it applies to.

Old comments that do not obey STE can stay. When you change a comment, write
it again in STE.

## Repository layout

| Path | Contents |
|---|---|
| `cmd/summarizator` | The service: wiring (`build`), schedules, main loop |
| `cmd/digestdry`, `cmd/podcastdry` | Tools that make a digest or an episode without posting |
| `internal/config` | All settings from the environment; `llm.go` has the model providers |
| `internal/source/*` | News sources; `feed/feeds.json` is the list of RSS/Atom feeds |
| `internal/orchestrator` | Polls the sources, merges duplicates, summarizes, queues stories |
| `internal/summarizer/agent` | The summarizer agent with tools (read page, search, GitHub) |
| `internal/report` | Feed reports: classification, merge of one event, rank, podcast material |
| `internal/digest` | Daily digests and deep dives |
| `internal/research` | Deep dive requests, limits and the worker |
| `internal/podcast` | Script writer, judge, TTS rendering, worker |
| `internal/model/claude`, `internal/model/openaicompat` | LLM clients |
| `internal/model/provider` | Makes the models from the configuration |
| `internal/publisher/telegram` | Telegram posts, keyboards, audio |
| `internal/store/postgres` | Postgres store and migrations |
| `internal/web`, `web/` | The site: Go API and React UI (embedded into the binary) |
| `deploy/providers` | One example `.env` block for each LLM provider |

## Build and test

```bash
go build ./...
go vet ./...
go test ./...
gofmt -l .            # must print nothing
```

Postgres tests need a server. They make and remove their own database:

```bash
docker run -d --rm --name hn-pg -p 55433:5432 -e POSTGRES_PASSWORD=postgres postgres:16-alpine
PODCAST_PG_URL='postgres://postgres:postgres@localhost:55433/postgres?sslmode=disable' go test ./internal/store/...
```

Tests with `Live` or `E2E` in the name call real APIs. They skip when their
environment variables are not set. Each test comment tells which variables
it needs. Do not make a normal test call a network service: use `httptest`.

Run the full stack with `docker compose up -d --build` (see README).

## Rules for changes

### Settings

- Read every setting in `internal/config`. Do not call `os.Getenv` in other
  packages.
- When you add a setting, also add it to:
  `configKeys` in `internal/config/config_test.go` and in
  `cmd/summarizator/wiring_test.go`, `.env.example` (when a user can need
  it) and the tables in README.
- Give a safe default. A feature that needs an external service is off by
  default.
- Do not put a private address, a key, a channel id or a personal name into
  a default, a test or an example. Use `example.com`, `localhost` or an
  obviously false value.

### Model providers

- A new OpenAI-compatible provider is one entry in `presets` in
  `internal/config/llm.go`, one file `deploy/providers/<name>.env` and one
  row in the README table. `TestProviderExamplesLoad` loads each example.
- Write in the example file the date when you checked the model names and
  the URL of the documentation.
- Do not send optional request fields by default. `reasoning_effort`,
  `tool_choice` and `response_format` cause errors on some providers.
- Claude 5.5 models refuse `temperature`, a forced `tool_choice` and an
  assistant prefill. Do not send them.
- Reasoning text of a model is never shown. A thought part (`Part.Thought`)
  must not go into a post, a page or an episode. Every loop that collects
  text from parts must skip thought parts.

### Sources

- A source implements `source.NewsSource`. Give it an `Info()` with a
  label, a section, a reference score (`Ref`) and a poll interval.
- Poll a site no more often than it needs. Send `web.UserAgent`.
- Obey the rules of a site. For example, the comment pages of Lobsters are
  not sent to the model (`Story.SkipComments`).
- The `ExternalID` of a story must be stable and short: the research button
  puts `rs:<source>:<id>` into 64 bytes of callback data.

### Database

- Migrations are in `migrate*` functions in `internal/store/postgres`. They
  run at each start. Write them so that they can run again with no effect:
  `CREATE ... IF NOT EXISTS`, `ADD COLUMN IF NOT EXISTS`.
- Do not remove or rename a column in a migration. Two versions of the
  service can run at the same time during a rolling update.
- Use a claim (`FOR UPDATE SKIP LOCKED` or a lease) for each job that two
  replicas can take.

### Telegram

- Telegram counts the length of a post in UTF-16 units of the visible text.
  The limit is 4096. Split long reports (`PublishReport` does this).
- Escape all text that comes from a source or a model before you put it
  into HTML.

### Prompts

- Prompts for the podcast are in `internal/podcast/prompts/*.txt`. The
  numbers in their rules come from measurements. Do not change a number
  without a new measurement.

## Commits

- Write the commit message in STE: a short subject line, a blank line, then
  what changed and why.
- Make one commit for one change. Run the build, `go vet` and the tests
  before you commit.
- Do not commit `.env`, keys, tokens or data from a real channel.

## License

The project uses the [MIT License](LICENSE). A contribution is accepted under
the same license.
