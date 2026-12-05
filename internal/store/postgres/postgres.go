package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"hackernews-summarizator/internal/canon"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

type Store struct {
	pool *pgxpool.Pool
}

func NewStore(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return &Store{pool: pool}, nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS processed_stories (
			source_name  TEXT NOT NULL,
			external_id  TEXT NOT NULL,
			title        TEXT,
			article_url  TEXT,
			discuss_url  TEXT,
			summary      TEXT,
			processed_at TIMESTAMPTZ DEFAULT NOW(),
			PRIMARY KEY (source_name, external_id)
		)
	`); err != nil {
		return err
	}

	// Popularity columns power the daily digest's "most discussed" ranking.
	// Added later, so existing deployments get them via ALTER.
	if _, err := pool.Exec(ctx, `
		ALTER TABLE processed_stories
			ADD COLUMN IF NOT EXISTS score        INTEGER NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS num_comments INTEGER NOT NULL DEFAULT 0
	`); err != nil {
		return err
	}

	// Tags were only ever used for the Telegram hashtags; the web UI filters by them.
	if _, err := pool.Exec(ctx, `
		ALTER TABLE processed_stories
			ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{}'
	`); err != nil {
		return err
	}

	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS digests (
			id           BIGSERIAL PRIMARY KEY,
			published_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			period_start TIMESTAMPTZ NOT NULL,
			period_end   TIMESTAMPTZ NOT NULL,
			title        TEXT,
			url          TEXT
		)
	`); err != nil {
		return err
	}

	// The digest article now lives here rather than on telegra.ph, so the site
	// serves it directly. `slug` is the public URL segment.
	if _, err := pool.Exec(ctx, `
		ALTER TABLE digests
			ADD COLUMN IF NOT EXISTS slug    TEXT,
			ADD COLUMN IF NOT EXISTS article TEXT NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS sources JSONB NOT NULL DEFAULT '[]'
	`); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS digests_slug_idx ON digests (slug) WHERE slug IS NOT NULL`,
	); err != nil {
		return err
	}

	// Feed and archive queries are always newest-first.
	if _, err := pool.Exec(ctx,
		`CREATE INDEX IF NOT EXISTS processed_stories_processed_at_idx ON processed_stories (processed_at DESC)`,
	); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`CREATE INDEX IF NOT EXISTS processed_stories_tags_idx ON processed_stories USING GIN (tags)`,
	); err != nil {
		return err
	}

	// The podcast is posted as a reply to the digest's channel announcement,
	// so the announcement's message id must outlive the digest run. NULL =
	// unknown (older digests, or the announcement failed).
	if _, err := pool.Exec(ctx,
		`ALTER TABLE digests ADD COLUMN IF NOT EXISTS announce_message_id BIGINT`,
	); err != nil {
		return err
	}

	if err := migratePodcasts(ctx, pool); err != nil {
		return err
	}
	if err := migrateResearch(ctx, pool); err != nil {
		return err
	}
	if err := migrateReport(ctx, pool); err != nil {
		return err
	}

	// The podcast queue scans digests by a published_at lookback window every
	// couple of minutes; the podcasts side is reached through its primary key.
	// LastDigestAt and the archive's ORDER BY benefit from the same index.
	_, err := pool.Exec(ctx,
		`CREATE INDEX IF NOT EXISTS digests_published_at_idx ON digests (published_at)`,
	)
	return err
}

// podcastsMigrationLock serializes migratePodcasts between pods that start
// together, so exactly one of them sees the table missing and seeds it.
const podcastsMigrationLock = 0x7064_6361_7374 // "pdcast"

// predatesPodcasts is the last_error of the rows migratePodcasts seeds.
const predatesPodcasts = "no episode: the digest predates the podcast feature"

// migratePodcasts creates the podcasts table: one row per digest, the podcast
// worker's state machine. The worker is a queue over this table, so the retry
// schedule (next_attempt_at) lives here and survives restarts.
//
// The table is created together with its seed, in one transaction: every
// digest that already exists gets a failed row, so switching the podcast on
// posts nothing old. Their announcement ids were never recorded (the column
// is new), so the newest one or two digests inside the lookback would
// otherwise go out as standalone posts hours after their announcements
// instead of as replies to them. The first episode in the channel is the
// first digest this build announces; the price is that the older digests get
// no player on the site either. A crash between creating and seeding rolls
// both back, so the next start seeds.
func migratePodcasts(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(podcastsMigrationLock)); err != nil {
		return err
	}
	var created bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('podcasts') IS NULL`).Scan(&created); err != nil {
		return err
	}
	// claim is the fencing token ClaimPodcast issues; SavePodcast only
	// writes for the current one.
	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS podcasts (
			digest_id       BIGINT PRIMARY KEY REFERENCES digests(id) ON DELETE CASCADE,
			status          TEXT NOT NULL DEFAULT 'pending',
			attempts        INTEGER NOT NULL DEFAULT 0,
			last_error      TEXT NOT NULL DEFAULT '',
			file_name       TEXT NOT NULL DEFAULT '',
			duration_sec    INTEGER NOT NULL DEFAULT 0,
			size_bytes      BIGINT NOT NULL DEFAULT 0,
			script          TEXT NOT NULL DEFAULT '',
			tg_message_id   BIGINT,
			next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			claim           BIGINT NOT NULL DEFAULT 0,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`); err != nil {
		return err
	}
	// A table made by the first podcast build predates claims.
	if _, err := tx.Exec(ctx,
		`ALTER TABLE podcasts ADD COLUMN IF NOT EXISTS claim BIGINT NOT NULL DEFAULT 0`,
	); err != nil {
		return err
	}
	if created {
		if _, err := tx.Exec(ctx,
			`INSERT INTO podcasts (digest_id, status, last_error)
			 SELECT id, 'failed', $1 FROM digests
			 ON CONFLICT (digest_id) DO NOTHING`, predatesPodcasts,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) IsProcessed(ctx context.Context, sourceName, externalID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM processed_stories WHERE source_name = $1 AND external_id = $2)
		     OR EXISTS(SELECT 1 FROM story_discussions WHERE source_name = $1 AND external_id = $2)`,
		sourceName, externalID,
	).Scan(&exists)
	return exists, err
}

// MarkProcessed records a published story. The channel post's id is kept
// (NULL when 0, "unknown"): the story's deep dive is announced as a reply to
// it and turns its button into a link.
//
// No tags are stored as an empty array: the summarizer leaves Tags nil when
// the model skips the tag line, and a NULL in the NOT NULL column failed
// this write after the post was already out, so the next run posted the
// story again.
func (s *Store) MarkProcessed(ctx context.Context, summary domain.Summary) error {
	if summary.Tags == nil {
		summary.Tags = []string{}
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO processed_stories (source_name, external_id, title, article_url, discuss_url, summary, processed_at, score, num_comments, tags, tg_message_id, awaiting_report, canonical_url)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11::bigint, 0), $12, NULLIF($13, ''))
		 ON CONFLICT (source_name, external_id) DO NOTHING`,
		summary.SourceName, summary.StoryID, summary.Title, summary.ArticleURL, summary.DiscussURL, summary.Text, summary.GeneratedAt,
		summary.Score, summary.NumComments, summary.Tags, summary.TelegramMsgID, summary.AwaitingReport, canon.URL(summary.ArticleURL),
	)
	return err
}

// SaveOnDemand records a summary the bot wrote for a link posted in the
// chat, with its reply's message id (summary.TelegramMsgID, 0 = not posted
// yet). Unlike MarkProcessed it overwrites: the link posted again gets a new
// summary and a new reply, and its page and its deep dive follow the newer
// one. A zero id keeps the stored one, so the save before the reply does not
// erase the post an earlier reply recorded.
func (s *Store) SaveOnDemand(ctx context.Context, summary domain.Summary) error {
	if summary.SourceName != domain.SourceOnDemand {
		return fmt.Errorf("save on-demand story %s/%s: not an on-demand story", summary.SourceName, summary.StoryID)
	}
	if summary.Tags == nil {
		summary.Tags = []string{}
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO processed_stories (source_name, external_id, title, article_url, discuss_url, summary, processed_at, score, num_comments, tags, tg_message_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11::bigint, 0))
		 ON CONFLICT (source_name, external_id) DO UPDATE SET
			title = EXCLUDED.title, article_url = EXCLUDED.article_url, discuss_url = EXCLUDED.discuss_url,
			summary = EXCLUDED.summary, processed_at = EXCLUDED.processed_at, tags = EXCLUDED.tags,
			tg_message_id = COALESCE(EXCLUDED.tg_message_id, processed_stories.tg_message_id)`,
		summary.SourceName, summary.StoryID, summary.Title, summary.ArticleURL, summary.DiscussURL, summary.Text, summary.GeneratedAt,
		summary.Score, summary.NumComments, summary.Tags, summary.TelegramMsgID,
	)
	return err
}

// RecentSummaries returns feed stories published in [since, until), most
// discussed first. Ranking weights comments over score — a story with heavy
// discussion is more digest-worthy than one that was merely upvoted. The
// links summarized on demand are left out: the daily digest reviews what
// Hacker News discussed, and they have neither score nor discussion.
func (s *Store) RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT source_name, external_id, title, article_url, discuss_url, summary, score, num_comments, processed_at
		   FROM processed_stories
		  WHERE processed_at >= $1 AND processed_at < $2
		    AND summary IS NOT NULL AND summary <> ''
		    AND source_name <> $4
		  ORDER BY (num_comments * 2 + score) DESC, processed_at DESC
		  LIMIT $3`,
		since, until, limit, domain.SourceOnDemand,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Summary
	for rows.Next() {
		var s domain.Summary
		if err := rows.Scan(&s.SourceName, &s.StoryID, &s.Title, &s.ArticleURL, &s.DiscussURL,
			&s.Text, &s.Score, &s.NumComments, &s.GeneratedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SaveDigest records a published digest: it both tells us whether a scheduled
// run already happened (the process may restart between runs) and stores the
// article the site serves. It returns the new row's id. A story's deep dive
// is a digest of kind story; the partial unique index keeps it to one per
// story, which SaveDigest reports as store.ErrStoryDigestExists.
func (s *Store) SaveDigest(ctx context.Context, d domain.Digest) (int64, error) {
	kind := cmp.Or(d.Kind, domain.DigestDaily)
	switch kind {
	case domain.DigestDaily, domain.DigestReport:
		if d.StorySource != "" || d.StoryExternalID != "" {
			return 0, fmt.Errorf("save digest %q: a daily digest names no story (got %s/%s)", d.Slug, d.StorySource, d.StoryExternalID)
		}
	case domain.DigestStory:
		if d.StorySource == "" || d.StoryExternalID == "" {
			return 0, fmt.Errorf("save digest %q: a story digest needs its story's source and id", d.Slug)
		}
	default:
		return 0, fmt.Errorf("save digest %q: unknown kind %q", d.Slug, d.Kind)
	}
	sources, err := json.Marshal(d.Sources)
	if err != nil {
		return 0, fmt.Errorf("marshal sources: %w", err)
	}
	var id int64
	err = s.pool.QueryRow(ctx,
		`INSERT INTO digests (period_start, period_end, title, url, slug, article, sources, kind, story_source, story_external_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''))
		 RETURNING id`,
		d.PeriodStart, d.PeriodEnd, d.Title, d.URL, d.Slug, d.Article, sources,
		kind, d.StorySource, d.StoryExternalID,
	).Scan(&id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == storyDigestIndex {
			return 0, fmt.Errorf("save digest of story %s/%s: %w", d.StorySource, d.StoryExternalID, store.ErrStoryDigestExists)
		}
		return 0, err
	}
	return id, nil
}

// SetDigestAnnouncement records the channel post that announced the digest.
// A zero messageID is stored as NULL ("unknown"), matching the domain's
// convention, so the podcast queue's grace rule treats both the same.
func (s *Store) SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE digests SET announce_message_id = NULLIF($2::bigint, 0) WHERE id = $1`,
		digestID, messageID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("digest %d not found", digestID)
	}
	return nil
}

// SlugTaken reports whether a digest slug is already in use, so a second digest
// on the same day gets a distinct URL instead of failing the unique index.
func (s *Store) SlugTaken(ctx context.Context, slug string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM digests WHERE slug = $1)`, slug).Scan(&exists)
	return exists, err
}

// --- Queries backing the web UI ---

const digestCols = `id, slug, title, article, url, sources, period_start, period_end, published_at, announce_message_id,
	kind, story_source, story_external_id`

func scanDigest(row interface {
	Scan(dest ...any) error
}) (domain.Digest, error) {
	var d domain.Digest
	var slug, storySource, storyID *string
	var raw []byte
	var announce *int64
	if err := row.Scan(&d.ID, &slug, &d.Title, &d.Article, &d.URL, &raw,
		&d.PeriodStart, &d.PeriodEnd, &d.PublishedAt, &announce,
		&d.Kind, &storySource, &storyID); err != nil {
		return domain.Digest{}, err
	}
	if slug != nil {
		d.Slug = *slug
	}
	if announce != nil {
		d.AnnounceMessageID = *announce
	}
	if storySource != nil {
		d.StorySource = *storySource
	}
	if storyID != nil {
		d.StoryExternalID = *storyID
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &d.Sources)
	}
	return d, nil
}

// ListDigests returns one page of the archive, newest first, plus the total.
// The archive is the daily digests: a story's deep dive is reached from its
// story, and a run of them would push the dailies off the first page.
func (s *Store) ListDigests(ctx context.Context, limit, offset int) ([]domain.Digest, int, error) {
	var total int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM digests WHERE slug IS NOT NULL AND kind = $1`, domain.DigestDaily).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT `+digestCols+` FROM digests WHERE slug IS NOT NULL AND kind = $3
		  ORDER BY published_at DESC LIMIT $1 OFFSET $2`, limit, offset, domain.DigestDaily)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []domain.Digest
	for rows.Next() {
		d, err := scanDigest(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, d)
	}
	return out, total, rows.Err()
}

// DigestBySlug returns one digest together with its archive neighbours: the
// previous and next daily digests. A story's deep dive is not part of that
// sequence and gets none; nor is it anyone's neighbour.
func (s *Store) DigestBySlug(ctx context.Context, slug string) (domain.Digest, *domain.DigestRef, *domain.DigestRef, error) {
	d, err := scanDigest(s.pool.QueryRow(ctx, `SELECT `+digestCols+` FROM digests WHERE slug = $1`, slug))
	if err != nil {
		return domain.Digest{}, nil, nil, err
	}
	if d.IsStory() {
		return d, nil, nil, nil
	}

	neighbour := func(cmp, order string) *domain.DigestRef {
		var r domain.DigestRef
		err := s.pool.QueryRow(ctx,
			`SELECT slug, title FROM digests
			  WHERE slug IS NOT NULL AND kind = $2 AND published_at `+cmp+` $1
			  ORDER BY published_at `+order+` LIMIT 1`, d.PublishedAt, domain.DigestDaily).Scan(&r.Slug, &r.Title)
		if err != nil {
			return nil
		}
		return &r
	}
	return d, neighbour("<", "DESC"), neighbour(">", "ASC"), nil
}

// ListStories returns one page of the story feed with optional tag and text filters.
func (s *Store) ListStories(ctx context.Context, f domain.StoryFilter) ([]domain.Summary, int, error) {
	where := `WHERE summary IS NOT NULL AND summary <> ''`
	args := []any{}
	if f.Tag != "" {
		args = append(args, f.Tag)
		where += fmt.Sprintf(` AND $%d = ANY(tags)`, len(args))
	}
	if f.Query != "" {
		args = append(args, "%"+f.Query+"%")
		where += fmt.Sprintf(` AND (title ILIKE $%d OR summary ILIKE $%d)`, len(args), len(args))
	}

	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM processed_stories `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, f.Limit, f.Offset)
	rows, err := s.pool.Query(ctx,
		`SELECT source_name, external_id, title, article_url, discuss_url, summary, score, num_comments, tags, processed_at
		   FROM processed_stories `+where+
			fmt.Sprintf(` ORDER BY processed_at DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []domain.Summary
	for rows.Next() {
		var m domain.Summary
		if err := rows.Scan(&m.SourceName, &m.StoryID, &m.Title, &m.ArticleURL, &m.DiscussURL,
			&m.Text, &m.Score, &m.NumComments, &m.Tags, &m.GeneratedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// StoryByID returns a single story summary, with the channel post it went out
// as (TelegramMsgID, 0 when unknown). A missing story is an error wrapping
// store.ErrNotFound (and pgx.ErrNoRows).
func (s *Store) StoryByID(ctx context.Context, source, externalID string) (domain.Summary, error) {
	var m domain.Summary
	var tgMsg *int64
	err := s.pool.QueryRow(ctx,
		`SELECT source_name, external_id, title, article_url, discuss_url, summary, score, num_comments, tags, processed_at,
		        tg_message_id
		   FROM processed_stories WHERE source_name = $1 AND external_id = $2`, source, externalID).
		Scan(&m.SourceName, &m.StoryID, &m.Title, &m.ArticleURL, &m.DiscussURL,
			&m.Text, &m.Score, &m.NumComments, &m.Tags, &m.GeneratedAt, &tgMsg)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Summary{}, fmt.Errorf("story %s/%s: %w (%w)", source, externalID, store.ErrNotFound, err)
	}
	if err != nil {
		return domain.Summary{}, fmt.Errorf("load story %s/%s: %w", source, externalID, err)
	}
	if tgMsg != nil {
		m.TelegramMsgID = *tgMsg
	}
	return m, nil
}

// TopTags returns the most used tags for the feed's filter.
func (s *Store) TopTags(ctx context.Context, limit int) ([]domain.TagCount, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tag, count(*) AS n FROM processed_stories, unnest(tags) AS tag
		  GROUP BY tag ORDER BY n DESC, tag ASC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.TagCount
	for rows.Next() {
		var t domain.TagCount
		if err := rows.Scan(&t.Tag, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// LastDigestAt returns when the most recent daily digest was published. Only
// the dailies count: the schedule skips a run within its dedup window of the
// last one, so a story's deep dive published at 19:50 would otherwise cancel
// the 20:00 digest, and it would shift the next window's start as well.
func (s *Store) LastDigestAt(ctx context.Context) (time.Time, bool, error) {
	var t time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT published_at FROM digests WHERE kind = $1 ORDER BY published_at DESC LIMIT 1`, domain.DigestDaily).Scan(&t)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	return t, true, nil
}

func (s *Store) Close() error {
	s.pool.Close()
	return nil
}
