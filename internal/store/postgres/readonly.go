package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"hackernews-summarizator/internal/domain"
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
// migrate; AnnounceMessageID stays 0.
func (s *Store) DigestForPodcast(ctx context.Context, slug string) (domain.Digest, error) {
	const cols = `id, slug, title, article, url, sources, period_start, period_end, published_at`
	var row pgx.Row
	if slug == "" {
		row = s.pool.QueryRow(ctx, `SELECT `+cols+` FROM digests WHERE slug IS NOT NULL ORDER BY published_at DESC, id DESC LIMIT 1`)
	} else {
		row = s.pool.QueryRow(ctx, `SELECT `+cols+` FROM digests WHERE slug = $1`, slug)
	}

	var d domain.Digest
	var gotSlug, title, url *string
	var raw []byte
	err := row.Scan(&d.ID, &gotSlug, &title, &d.Article, &url, &raw, &d.PeriodStart, &d.PeriodEnd, &d.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		if slug == "" {
			return domain.Digest{}, errors.New("no digest stored yet")
		}
		return domain.Digest{}, fmt.Errorf("no digest with slug %q", slug)
	}
	if err != nil {
		return domain.Digest{}, fmt.Errorf("load digest %q: %w", slug, err)
	}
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
