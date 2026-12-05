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
//
// A story's deep dive is queued like a daily digest, with one exception to
// the announcement grace: when its story has no known channel post, no
// announcement is coming (the deep dive lives on the site only), so its
// episode need not wait the grace out for one.
//
// Daily digests go first, then the oldest. The worker makes one episode at a
// time, and a deep dive's takes ~12.5 minutes (the E2E: script 10m52s, TTS
// 1m15s, encode 23s) while the research can store one every ~3.5 minutes, up
// to its daily cap. A few presses just before the 06:00/20:00 run would
// otherwise queue the day's episode — a reply to that evening's announcement
// — behind all of them. A daily episode still waits for the one job already
// running. Deep dives cannot starve: there are two dailies a day, and one in
// backoff or in its grace is not due.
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
		         OR d.published_at < NOW() - make_interval(secs => $3::double precision)
		         OR (d.kind = $5 AND NOT EXISTS (
		                SELECT 1 FROM processed_stories s
		                 WHERE s.source_name = d.story_source AND s.external_id = d.story_external_id
		                   AND s.tg_message_id IS NOT NULL)))
		  ORDER BY (d.kind = $5), d.published_at, d.id
		  LIMIT $4`,
		since, []string{domain.PodcastPending, domain.PodcastRendered}, grace, lim, domain.DigestStory,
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

// podcastCols is the full podcast row as ClaimPodcast returns it.
const podcastCols = `digest_id, status, attempts, last_error, file_name, duration_sec, size_bytes,
	script, tg_message_id, updated_at, claim`

// ClaimPodcast implements store.PodcastStore in one statement, so the check
// that the job is due and the claim cannot be split by another replica's:
// the UPDATE takes an existing due row (a concurrent UPDATE waits for the row
// lock, then re-checks next_attempt_at, finds it moved and skips), the INSERT
// creates a missing one (a concurrent INSERT hits the conflict and does
// nothing). A row exists or not, so at most one of the two returns it. The
// lease is added to the database clock, the one the queue compares against.
func (s *Store) ClaimPodcast(ctx context.Context, digestID int64, lease time.Duration) (domain.Podcast, bool, error) {
	secs := max(lease, 0).Seconds()
	row := s.pool.QueryRow(ctx,
		`WITH upd AS (
		      UPDATE podcasts
		         SET next_attempt_at = NOW() + make_interval(secs => $2::double precision),
		             claim = claim + 1,
		             updated_at = NOW()
		       WHERE digest_id = $1 AND status = ANY($3) AND next_attempt_at <= NOW()
		   RETURNING `+podcastCols+`
		 ), ins AS (
		      INSERT INTO podcasts (digest_id, status, next_attempt_at, claim)
		      VALUES ($1, $4, NOW() + make_interval(secs => $2::double precision), 1)
		      ON CONFLICT (digest_id) DO NOTHING
		   RETURNING `+podcastCols+`
		 )
		 SELECT `+podcastCols+` FROM upd
		  UNION ALL
		 SELECT `+podcastCols+` FROM ins`,
		digestID, secs, []string{domain.PodcastPending, domain.PodcastRendered}, domain.PodcastPending,
	)
	var p domain.Podcast
	var tgMsg *int64
	err := row.Scan(&p.DigestID, &p.Status, &p.Attempts, &p.LastError, &p.FileName, &p.DurationSec,
		&p.SizeBytes, &p.Script, &tgMsg, &p.UpdatedAt, &p.Claim)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Podcast{}, false, nil
	}
	if err != nil {
		return domain.Podcast{}, false, fmt.Errorf("claim podcast %d: %w", digestID, err)
	}
	if tgMsg != nil {
		p.TelegramMsgID = *tgMsg
	}
	return p, true, nil
}

// SavePodcast implements store.PodcastStore. Every column is overwritten, so
// the caller passes the full state it wants (the worker holds the whole row
// ClaimPodcast returned). The row always exists: only a claim creates it.
func (s *Store) SavePodcast(ctx context.Context, p domain.Podcast, retryIn time.Duration) error {
	status := p.Status
	if status == "" {
		status = domain.PodcastPending
	}
	switch status {
	case domain.PodcastPending, domain.PodcastRendered, domain.PodcastPublished, domain.PodcastFailed:
	default:
		return fmt.Errorf("save podcast %d: unknown status %q", p.DigestID, status)
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE podcasts SET
		     status          = $2,
		     attempts        = $3,
		     last_error      = $4,
		     file_name       = $5,
		     duration_sec    = $6,
		     size_bytes      = $7,
		     script          = $8,
		     tg_message_id   = NULLIF($9::bigint, 0),
		     next_attempt_at = NOW() + make_interval(secs => $10::double precision),
		     updated_at      = NOW()
		  WHERE digest_id = $1
		    AND status <> $12
		    AND (claim = $11 OR $2::text = $12)`,
		p.DigestID, status, p.Attempts, pgText(truncateRunes(p.LastError, maxLastErrorRunes)),
		p.FileName, p.DurationSec, p.SizeBytes, pgText(p.Script), p.TelegramMsgID,
		max(retryIn, 0).Seconds(), p.Claim, domain.PodcastPublished,
	)
	if err != nil {
		return fmt.Errorf("save podcast %d: %w", p.DigestID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("save podcast %d (%s): %w", p.DigestID, status, store.ErrNotClaimed)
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
