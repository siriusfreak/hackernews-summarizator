package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

var _ store.ResearchStore = (*Store)(nil)

const (
	// storyDigestIndex keeps a story to one deep dive; SaveDigest names it
	// when it reports store.ErrStoryDigestExists.
	storyDigestIndex = "digests_story_idx"
	// uniqueViolation is SQLSTATE unique_violation.
	uniqueViolation = "23505"

	// researchRequestLock serializes RequestResearch in the database, across
	// connections and replicas, so the caps it counts cannot be passed twice
	// by two presses that each saw the count below the cap.
	researchRequestLock = 0x7273_6368 // "rsch"

	// researchRequeueAfter: a failed request stays failed this long before a
	// press may queue it again, so the button is not a retry loop against a
	// story the research keeps failing on.
	researchRequeueAfter = time.Hour
	// researchCapWindow is the rolling window both caps count requests in.
	researchCapWindow = 24 * time.Hour
)

// migrateResearch adds what the deep dive into one story needs. Everything is
// additive and cheap on the production tables (~6k stories, ~100 digests):
// the columns are nullable or have a constant default, which Postgres adds
// without rewriting the table, and existing digests become daily ones.
//
//   - digests.kind / story_*: the deep dive is a digest of kind story, so the
//     podcast worker makes its episode like any other; the partial unique
//     index keeps one per story.
//   - processed_stories.tg_message_id: the feed item's channel post, which the
//     deep dive replies to and whose button turns into a link to it. NULL for
//     everything posted before (unknown).
//   - research_requests: one row per story, the request and the worker's queue.
//   - research_request_log: one row per request that passed the caps, which
//     is what the caps count. The requests table cannot count them: a failed
//     request queued again is the same row, and it counts again.
func migrateResearch(ctx context.Context, pool *pgxpool.Pool) error {
	for _, q := range []string{
		`ALTER TABLE digests
			ADD COLUMN IF NOT EXISTS kind              TEXT NOT NULL DEFAULT 'daily',
			ADD COLUMN IF NOT EXISTS story_source      TEXT,
			ADD COLUMN IF NOT EXISTS story_external_id TEXT`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ` + storyDigestIndex + `
			ON digests (story_source, story_external_id) WHERE kind = 'story'`,
		`ALTER TABLE processed_stories ADD COLUMN IF NOT EXISTS tg_message_id BIGINT`,
		`CREATE TABLE IF NOT EXISTS research_requests (
			source          TEXT NOT NULL,
			external_id     TEXT NOT NULL,
			status          TEXT NOT NULL,
			requested_via   TEXT NOT NULL,
			requester_id    BIGINT NOT NULL DEFAULT 0,
			attempts        INT NOT NULL DEFAULT 0,
			last_error      TEXT NOT NULL DEFAULT '',
			digest_id       BIGINT REFERENCES digests(id) ON DELETE SET NULL,
			lease_until     TIMESTAMPTZ,
			next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			requested_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (source, external_id)
		)`,
		`CREATE TABLE IF NOT EXISTS research_request_log (
			id            BIGSERIAL PRIMARY KEY,
			source        TEXT NOT NULL,
			external_id   TEXT NOT NULL,
			requested_via TEXT NOT NULL,
			requester_id  BIGINT NOT NULL DEFAULT 0,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS research_request_log_created_idx ON research_request_log (created_at)`,
		// The site's own cap counts its requests alone.
		`CREATE INDEX IF NOT EXISTS research_request_log_via_idx ON research_request_log (requested_via, created_at)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("research migration: %w", err)
		}
	}
	return nil
}

// researchCols is a research request as the domain has it, digest slug
// joined; the table is aliased r and digests d.
const researchCols = `r.source, r.external_id, r.status, r.requested_via, r.requester_id, r.attempts,
	r.last_error, COALESCE(r.digest_id, 0), COALESCE(d.slug, ''), r.requested_at, r.updated_at`

func scanResearch(row pgx.Row) (domain.ResearchRequest, error) {
	var r domain.ResearchRequest
	err := row.Scan(&r.Source, &r.ExternalID, &r.Status, &r.RequestedVia, &r.RequesterID, &r.Attempts,
		&r.LastError, &r.DigestID, &r.DigestSlug, &r.RequestedAt, &r.UpdatedAt)
	return r, err
}

// querier is what both the pool and a transaction offer.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func researchFor(ctx context.Context, q querier, source, externalID string) (domain.ResearchRequest, bool, error) {
	r, err := scanResearch(q.QueryRow(ctx,
		`SELECT `+researchCols+`
		   FROM research_requests r LEFT JOIN digests d ON d.id = r.digest_id
		  WHERE r.source = $1 AND r.external_id = $2`, source, externalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ResearchRequest{}, false, nil
	}
	if err != nil {
		return domain.ResearchRequest{}, false, fmt.Errorf("load research request %s/%s: %w", source, externalID, err)
	}
	return r, true, nil
}

// ResearchFor implements store.ResearchStore.
func (s *Store) ResearchFor(ctx context.Context, source, externalID string) (domain.ResearchRequest, bool, error) {
	return researchFor(ctx, s.pool, source, externalID)
}

// RequestResearch implements store.ResearchStore. The whole decision runs in
// one transaction under an advisory lock that every RequestResearch takes, so
// the counts it compares with the caps cannot change until it commits: of any
// number of simultaneous presses exactly as many pass as the caps have room
// for. The rate is a few presses a day, so serializing them costs nothing.
//
// The site's requests have a cap of their own inside the global one. The
// site's POST needs no account, so without it one script (or a page making
// its visitors' browsers post) could spend the whole day's budget, and every
// channel reader pressing the button would get «лимит исчерпан» — and would
// pick which channel posts get a deep-dive reply. With it, Telegram presses
// always keep dailyLimit − siteDailyLimit of the budget.
func (s *Store) RequestResearch(ctx context.Context, source, externalID, via string, requesterID int64, dailyLimit, userDailyLimit, siteDailyLimit int) (domain.ResearchRequest, domain.ResearchOutcome, error) {
	switch via {
	case domain.ResearchViaTelegram, domain.ResearchViaSite:
	default:
		return domain.ResearchRequest{}, 0, fmt.Errorf("request research %s/%s: unknown channel %q", source, externalID, via)
	}
	fail := func(what string, err error) (domain.ResearchRequest, domain.ResearchOutcome, error) {
		return domain.ResearchRequest{}, 0, fmt.Errorf("request research %s/%s: %s: %w", source, externalID, what, err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail("begin", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(researchRequestLock)); err != nil {
		return fail("lock", err)
	}

	// The story's request so far, locked: the worker changes rows without
	// the advisory lock. It is queued again when it failed over an hour ago,
	// or when it is done but its digest is gone: an operator deleted a bad
	// deep dive to have it written again (digest_id is ON DELETE SET NULL).
	// Left done, the story page would show «Разбор готов.» with nothing to
	// open, the bot would promise a link the post does not have, and nothing
	// short of SQL on research_requests could ever research the story again.
	var requeue bool
	existing, err := scanResearch(extraScan{tx.QueryRow(ctx,
		`SELECT `+researchCols+`,
		        (r.status = $3 AND r.updated_at < NOW() - make_interval(secs => $4::double precision))
		        OR (r.status = $5 AND r.digest_id IS NULL)
		   FROM research_requests r LEFT JOIN digests d ON d.id = r.digest_id
		  WHERE r.source = $1 AND r.external_id = $2
		    FOR UPDATE OF r`,
		source, externalID, domain.ResearchFailed, researchRequeueAfter.Seconds(), domain.ResearchDone), []any{&requeue}})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fail("load", err)
	case !requeue:
		// Queued, running, done, or failed too recently: one request per
		// story, whoever asks.
		return existing, domain.ResearchExisting, nil
	}

	var known bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM processed_stories WHERE source_name = $1 AND external_id = $2)`,
		source, externalID).Scan(&known); err != nil {
		return fail("check story", err)
	}
	if !known {
		return existing, domain.ResearchUnknownStory, nil
	}

	window := researchCapWindow.Seconds()
	if dailyLimit > 0 {
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM research_request_log
			  WHERE created_at > NOW() - make_interval(secs => $1::double precision)`, window).Scan(&n); err != nil {
			return fail("count requests", err)
		}
		if n >= dailyLimit {
			return existing, domain.ResearchLimited, nil
		}
	}
	if siteDailyLimit > 0 && via == domain.ResearchViaSite {
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM research_request_log
			  WHERE requested_via = $1 AND created_at > NOW() - make_interval(secs => $2::double precision)`,
			domain.ResearchViaSite, window).Scan(&n); err != nil {
			return fail("count the site's requests", err)
		}
		if n >= siteDailyLimit {
			return existing, domain.ResearchLimited, nil
		}
	}
	if userDailyLimit > 0 && requesterID != 0 {
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM research_request_log
			  WHERE requester_id = $1 AND created_at > NOW() - make_interval(secs => $2::double precision)`,
			requesterID, window).Scan(&n); err != nil {
			return fail("count the user's requests", err)
		}
		if n >= userDailyLimit {
			return existing, domain.ResearchUserLimited, nil
		}
	}

	// A new request, or a failed one queued again as if new: its old
	// attempts and error belong to the request that failed.
	if _, err := tx.Exec(ctx,
		`INSERT INTO research_requests (source, external_id, status, requested_via, requester_id)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (source, external_id) DO UPDATE SET
		     status          = EXCLUDED.status,
		     requested_via   = EXCLUDED.requested_via,
		     requester_id    = EXCLUDED.requester_id,
		     attempts        = 0,
		     last_error      = '',
		     digest_id       = NULL,
		     lease_until     = NULL,
		     next_attempt_at = NOW(),
		     requested_at    = NOW(),
		     updated_at      = NOW()`,
		source, externalID, domain.ResearchQueued, via, requesterID); err != nil {
		return fail("save", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO research_request_log (source, external_id, requested_via, requester_id) VALUES ($1, $2, $3, $4)`,
		source, externalID, via, requesterID); err != nil {
		return fail("log", err)
	}
	created, ok, err := researchFor(ctx, tx, source, externalID)
	if err != nil || !ok {
		return fail("reload", cmpErr(err, "the request vanished"))
	}
	if err := tx.Commit(ctx); err != nil {
		return fail("commit", err)
	}
	return created, domain.ResearchCreated, nil
}

// ClaimResearch implements store.ResearchStore in one statement: the
// subquery locks the chosen row and SKIP LOCKED makes a concurrent claim pass
// over it, so of any number of workers exactly one gets each request. A
// running request whose lease ran out is its dead worker's and is claimed
// again; that counts as an attempt too, so a request that kills its worker
// cannot loop.
func (s *Store) ClaimResearch(ctx context.Context, lease time.Duration) (domain.ResearchRequest, bool, error) {
	r, err := scanResearch(s.pool.QueryRow(ctx,
		`WITH claimed AS (
		      UPDATE research_requests
		         SET status = $2,
		             attempts = attempts + 1,
		             lease_until = NOW() + make_interval(secs => $1::double precision),
		             updated_at = NOW()
		       WHERE (source, external_id) = (
		              SELECT source, external_id FROM research_requests
		               WHERE (status = $3 AND next_attempt_at <= NOW())
		                  OR (status = $2 AND lease_until <= NOW())
		               ORDER BY requested_at, source, external_id
		               LIMIT 1
		                 FOR UPDATE SKIP LOCKED)
		   RETURNING *
		 )
		 SELECT `+researchCols+` FROM claimed r LEFT JOIN digests d ON d.id = r.digest_id`,
		max(lease, 0).Seconds(), domain.ResearchRunning, domain.ResearchQueued))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ResearchRequest{}, false, nil
	}
	if err != nil {
		return domain.ResearchRequest{}, false, fmt.Errorf("claim research: %w", err)
	}
	return r, true, nil
}

// FinishResearch implements store.ResearchStore.
func (s *Store) FinishResearch(ctx context.Context, source, externalID string, digestID int64) error {
	if digestID <= 0 {
		return fmt.Errorf("finish research %s/%s: invalid digest id %d", source, externalID, digestID)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE research_requests
		    SET status = $3, digest_id = $4, last_error = '', lease_until = NULL, updated_at = NOW()
		  WHERE source = $1 AND external_id = $2`,
		source, externalID, domain.ResearchDone, digestID)
	if err != nil {
		return fmt.Errorf("finish research %s/%s: %w", source, externalID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("finish research %s/%s: %w", source, externalID, store.ErrNotFound)
	}
	return nil
}

// FailResearch implements store.ResearchStore.
func (s *Store) FailResearch(ctx context.Context, source, externalID, errMsg string, retry bool, retryIn time.Duration) error {
	status := domain.ResearchFailed
	if retry {
		status = domain.ResearchQueued
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE research_requests
		    SET status = $3, last_error = $4, lease_until = NULL,
		        next_attempt_at = NOW() + make_interval(secs => $5::double precision), updated_at = NOW()
		  WHERE source = $1 AND external_id = $2 AND status = $6`,
		source, externalID, status, pgText(truncateRunes(errMsg, maxLastErrorRunes)),
		max(retryIn, 0).Seconds(), domain.ResearchRunning)
	if err != nil {
		return fmt.Errorf("fail research %s/%s: %w", source, externalID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("fail research %s/%s: %w", source, externalID, store.ErrResearchNotRunning)
	}
	return nil
}

// ReleaseResearch implements store.ResearchStore.
func (s *Store) ReleaseResearch(ctx context.Context, source, externalID string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE research_requests
		    SET status = $3, attempts = GREATEST(attempts - 1, 0), lease_until = NULL,
		        next_attempt_at = NOW(), updated_at = NOW()
		  WHERE source = $1 AND external_id = $2 AND status = $4`,
		source, externalID, domain.ResearchQueued, domain.ResearchRunning)
	if err != nil {
		return fmt.Errorf("release research %s/%s: %w", source, externalID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("release research %s/%s: %w", source, externalID, store.ErrResearchNotRunning)
	}
	return nil
}

// StoryResearchDigest returns the deep dive written about a story, ok=false
// when there is none. The research worker asks before writing one, so a
// retry after an attempt that saved its article but failed afterwards (the
// announcement, the final write) finishes with that article instead of
// paying for a second.
func (s *Store) StoryResearchDigest(ctx context.Context, source, externalID string) (domain.Digest, bool, error) {
	d, err := scanDigest(s.pool.QueryRow(ctx,
		`SELECT `+digestCols+` FROM digests WHERE kind = $1 AND story_source = $2 AND story_external_id = $3`,
		domain.DigestStory, source, externalID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Digest{}, false, nil
	}
	if err != nil {
		return domain.Digest{}, false, fmt.Errorf("load the deep dive of %s/%s: %w", source, externalID, err)
	}
	return d, true, nil
}

// cmpErr returns err, or a new error saying what when err is nil.
func cmpErr(err error, what string) error {
	if err != nil {
		return err
	}
	return errors.New(what)
}
