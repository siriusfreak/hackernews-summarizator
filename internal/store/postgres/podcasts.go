package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

var (
	_ store.DigestStore  = (*Store)(nil)
	_ store.PodcastStore = (*Store)(nil)
)

// maxLastErrorRunes caps what a failed attempt leaves in the row. ffmpeg and
// HTTP errors can carry kilobytes of output; the row only needs enough to say
// what went wrong.
const maxLastErrorRunes = 2000

// PodcastQueue implements store.PodcastStore. Eligibility is decided in SQL
// against the database clock, the same clock that stamped published_at and
// next_attempt_at, so a skewed pod clock cannot make a job due early or late.
func (s *Store) PodcastQueue(ctx context.Context, since time.Time, announceGrace time.Duration, limit int) ([]store.PodcastJob, error) {
	var lim any // NULL = LIMIT ALL
	if limit > 0 {
		lim = limit
	}
	grace := max(announceGrace, 0).Seconds()

	rows, err := s.pool.Query(ctx,
		`SELECT `+qualifiedDigestCols("d")+`,
		        p.digest_id IS NOT NULL,
		        COALESCE(p.status, ''), COALESCE(p.attempts, 0), COALESCE(p.last_error, ''),
		        COALESCE(p.file_name, ''), COALESCE(p.duration_sec, 0), COALESCE(p.size_bytes, 0),
		        COALESCE(p.script, ''), p.tg_message_id, p.updated_at
		   FROM digests d
		   LEFT JOIN podcasts p ON p.digest_id = d.id
		  WHERE d.slug IS NOT NULL
		    AND d.published_at >= $1
		    AND (p.digest_id IS NULL
		         OR (p.status = ANY($2) AND p.next_attempt_at <= NOW()))
		    AND (d.announce_message_id IS NOT NULL
		         OR d.published_at < NOW() - make_interval(secs => $3::double precision))
		  ORDER BY d.published_at, d.id
		  LIMIT $4`,
		since, []string{domain.PodcastPending, domain.PodcastRendered}, grace, lim,
	)
	if err != nil {
		return nil, fmt.Errorf("query podcast queue: %w", err)
	}
	defer rows.Close()

	var out []store.PodcastJob
	for rows.Next() {
		var job store.PodcastJob
		var p domain.Podcast
		var tgMsg *int64
		var updated *time.Time
		d, err := scanDigest(extraScan{rows, []any{
			&job.Exists,
			&p.Status, &p.Attempts, &p.LastError,
			&p.FileName, &p.DurationSec, &p.SizeBytes,
			&p.Script, &tgMsg, &updated,
		}})
		if err != nil {
			return nil, fmt.Errorf("scan podcast queue: %w", err)
		}
		p.DigestID = d.ID
		if tgMsg != nil {
			p.TelegramMsgID = *tgMsg
		}
		if updated != nil {
			p.UpdatedAt = *updated
		}
		if !job.Exists {
			p.Status = domain.PodcastPending
		}
		job.Digest = d
		job.Podcast = p
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read podcast queue: %w", err)
	}
	return out, nil
}

// SavePodcast implements store.PodcastStore: it upserts the row by digest id.
// Every column is overwritten, so the caller passes the full state it wants
// (the worker always holds the whole row it read from the queue).
func (s *Store) SavePodcast(ctx context.Context, p domain.Podcast, nextAttemptAt time.Time) error {
	status := p.Status
	if status == "" {
		status = domain.PodcastPending
	}
	switch status {
	case domain.PodcastPending, domain.PodcastRendered, domain.PodcastPublished, domain.PodcastFailed:
	default:
		return fmt.Errorf("save podcast %d: unknown status %q", p.DigestID, status)
	}

	var next any // NULL = now, on the database clock
	if !nextAttemptAt.IsZero() {
		next = nextAttemptAt
	}

	_, err := s.pool.Exec(ctx,
		`INSERT INTO podcasts (digest_id, status, attempts, last_error, file_name, duration_sec,
		                       size_bytes, script, tg_message_id, next_attempt_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9::bigint, 0),
		         COALESCE($10::timestamptz, NOW()), NOW())
		 ON CONFLICT (digest_id) DO UPDATE SET
		     status          = EXCLUDED.status,
		     attempts        = EXCLUDED.attempts,
		     last_error      = EXCLUDED.last_error,
		     file_name       = EXCLUDED.file_name,
		     duration_sec    = EXCLUDED.duration_sec,
		     size_bytes      = EXCLUDED.size_bytes,
		     script          = EXCLUDED.script,
		     tg_message_id   = EXCLUDED.tg_message_id,
		     next_attempt_at = EXCLUDED.next_attempt_at,
		     updated_at      = NOW()`,
		p.DigestID, status, p.Attempts, pgText(truncateRunes(p.LastError, maxLastErrorRunes)),
		p.FileName, p.DurationSec, p.SizeBytes, pgText(p.Script), p.TelegramMsgID, next,
	)
	if err != nil {
		return fmt.Errorf("save podcast %d: %w", p.DigestID, err)
	}
	return nil
}

// DigestPodcast returns the podcast of a digest for the site. ok is true only
// when an MP3 was rendered (file_name set) — including one that later failed
// to post to Telegram: the file is still playable. The script is not loaded;
// the page never shows it and it is the one large column.
func (s *Store) DigestPodcast(ctx context.Context, digestID int64) (domain.Podcast, bool, error) {
	var p domain.Podcast
	var tgMsg *int64
	err := s.pool.QueryRow(ctx,
		`SELECT digest_id, status, attempts, last_error, file_name, duration_sec, size_bytes,
		        tg_message_id, updated_at
		   FROM podcasts
		  WHERE digest_id = $1 AND file_name <> ''`, digestID).
		Scan(&p.DigestID, &p.Status, &p.Attempts, &p.LastError, &p.FileName, &p.DurationSec,
			&p.SizeBytes, &tgMsg, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Podcast{}, false, nil
		}
		return domain.Podcast{}, false, fmt.Errorf("load podcast of digest %d: %w", digestID, err)
	}
	if tgMsg != nil {
		p.TelegramMsgID = *tgMsg
	}
	return p, true, nil
}

// qualifiedDigestCols prefixes digestCols with a table alias for joins, so the
// column list (and scanDigest's order) stays defined in one place.
func qualifiedDigestCols(alias string) string {
	cols := strings.Split(digestCols, ",")
	for i, c := range cols {
		cols[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(cols, ", ")
}

// extraScan lets scanDigest read a row that carries more columns after the
// digest ones: the extra destinations are appended to whatever it scans.
type extraScan struct {
	row   interface{ Scan(dest ...any) error }
	extra []any
}

func (e extraScan) Scan(dest ...any) error {
	return e.row.Scan(append(dest, e.extra...)...)
}

// pgText makes a string storable in a TEXT column: Postgres rejects NUL bytes
// and invalid UTF-8, and error text from subprocesses can contain either. A
// rejected write would lose the failure record and retry the job forever.
func pgText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	return strings.ReplaceAll(s, "\x00", "")
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
