package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// OpenReadOnly connects for local tools (cmd/podcastdry) that read the
// production database from a laptop. Unlike NewStore it does not migrate —
// running the service's migrations from a dry run would ALTER the production
// schema ahead of the deploy that needs it — and every session is opened with
// default_transaction_read_only, so a stray write fails in Postgres instead of
// landing.
func OpenReadOnly(ctx context.Context, databaseURL string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{pool: pool}, nil
}

// DigestForPodcast loads the digest with slug, or the newest one when slug is
// empty. It reads only the columns that predate the podcast migrations (no
// announce_message_id), so it works on a database OpenReadOnly did not
// migrate; AnnounceMessageID stays 0. The kind and the story are read where
// the research migration has added them, so a dry run of a story's deep dive
// gets the story's framing; before it, every digest is a daily one.
func (s *Store) DigestForPodcast(ctx context.Context, slug string) (domain.Digest, error) {
	var hasKind bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_schema = current_schema() AND table_name = 'digests'
		                   AND column_name = 'story_external_id')`).Scan(&hasKind); err != nil {
		return domain.Digest{}, fmt.Errorf("inspect the digests table: %w", err)
	}
	cols := `id, slug, title, article, url, sources, period_start, period_end, published_at`
	if hasKind {
		cols += `, kind, COALESCE(story_source, ''), COALESCE(story_external_id, '')`
	}
	var row pgx.Row
	if slug == "" {
		row = s.pool.QueryRow(ctx, `SELECT `+cols+` FROM digests WHERE slug IS NOT NULL ORDER BY published_at DESC, id DESC LIMIT 1`)
	} else {
		row = s.pool.QueryRow(ctx, `SELECT `+cols+` FROM digests WHERE slug = $1`, slug)
	}

	var d domain.Digest
	var gotSlug, title, url *string
	var raw []byte
	dest := []any{&d.ID, &gotSlug, &title, &d.Article, &url, &raw, &d.PeriodStart, &d.PeriodEnd, &d.PublishedAt}
	if hasKind {
		dest = append(dest, &d.Kind, &d.StorySource, &d.StoryExternalID)
	}
	err := row.Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		if slug == "" {
			return domain.Digest{}, errors.New("no digest stored yet")
		}
		return domain.Digest{}, fmt.Errorf("no digest with slug %q", slug)
	}
	if err != nil {
		return domain.Digest{}, fmt.Errorf("load digest %q: %w", slug, err)
	}
	d.Kind = cmp.Or(d.Kind, domain.DigestDaily)
	for dst, src := range map[*string]*string{&d.Slug: gotSlug, &d.Title: title, &d.URL: url} {
		if src != nil {
			*dst = *src
		}
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &d.Sources); err != nil {
			return domain.Digest{}, fmt.Errorf("digest %q sources: %w", d.Slug, err)
		}
	}
	return d, nil
}

// StoryForDryRun loads a story like StoryByID, on a database OpenReadOnly did
// not migrate. processed_stories.tg_message_id comes with the research
// migration, so before that deploy production has no such column and
// StoryByID's SELECT fails there (`column "tg_message_id" does not exist`):
// `digestdry -story` could not preview a deep dive on the only database that
// holds the real stories. The column is read where it exists; TelegramMsgID
// stays 0 otherwise (a dry run posts nothing to reply to anyway). A missing
// story is an error wrapping store.ErrNotFound, as with StoryByID.
func (s *Store) StoryForDryRun(ctx context.Context, source, externalID string) (domain.Summary, error) {
	var hasMsgID bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                 WHERE table_schema = current_schema() AND table_name = 'processed_stories'
		                   AND column_name = 'tg_message_id')`).Scan(&hasMsgID); err != nil {
		return domain.Summary{}, fmt.Errorf("inspect the processed_stories table: %w", err)
	}
	cols := `source_name, external_id, COALESCE(title, ''), COALESCE(article_url, ''), COALESCE(discuss_url, ''),
	         COALESCE(summary, ''), score, num_comments, tags, processed_at`
	var m domain.Summary
	var tgMsg *int64
	dest := []any{&m.SourceName, &m.StoryID, &m.Title, &m.ArticleURL, &m.DiscussURL,
		&m.Text, &m.Score, &m.NumComments, &m.Tags, &m.GeneratedAt}
	if hasMsgID {
		cols += `, tg_message_id`
		dest = append(dest, &tgMsg)
	}
	err := s.pool.QueryRow(ctx,
		`SELECT `+cols+` FROM processed_stories WHERE source_name = $1 AND external_id = $2`, source, externalID).
		Scan(dest...)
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
