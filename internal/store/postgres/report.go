package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"hackernews-summarizator/internal/domain"
)

// migrateReport adds the feed report's queue: a story summarized with
// REPORT_AT set is stored awaiting_report and gets its post (tg_message_id)
// and its number in it (report_pos) when the next report goes out. Existing
// rows default to false: they were posted on their own.
func migrateReport(ctx context.Context, pool *pgxpool.Pool) error {
	for _, q := range []string{
		`ALTER TABLE processed_stories
			ADD COLUMN IF NOT EXISTS awaiting_report BOOLEAN NOT NULL DEFAULT false,
			ADD COLUMN IF NOT EXISTS report_pos      INTEGER`,
		`CREATE INDEX IF NOT EXISTS processed_stories_awaiting_report_idx
			ON processed_stories (processed_at) WHERE awaiting_report`,
		`CREATE INDEX IF NOT EXISTS processed_stories_tg_message_idx
			ON processed_stories (tg_message_id) WHERE report_pos IS NOT NULL`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("migrate report: %w", err)
		}
	}
	return nil
}

// ClaimReport takes every story awaiting the report, atomically: of two
// replicas firing at the same minute (a rolling update) only one gets them.
// The stories come back most discussed first, the order the report lists
// them in. A claimed story that is never posted must be handed back with
// RequeueReport; one lost to a crash in between stays on the site only.
func (s *Store) ClaimReport(ctx context.Context) ([]domain.Summary, error) {
	rows, err := s.pool.Query(ctx,
		`WITH claimed AS (
		   UPDATE processed_stories p SET awaiting_report = false
		     FROM (SELECT source_name, external_id FROM processed_stories
		            WHERE awaiting_report FOR UPDATE SKIP LOCKED) c
		    WHERE p.source_name = c.source_name AND p.external_id = c.external_id
		   RETURNING p.source_name, p.external_id, p.title, p.article_url, p.discuss_url,
		             p.summary, p.score, p.num_comments, p.tags, p.processed_at
		 )
		 SELECT * FROM claimed ORDER BY (num_comments * 2 + score) DESC, processed_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("claim report: %w", err)
	}
	defer rows.Close()
	var out []domain.Summary
	for rows.Next() {
		var m domain.Summary
		var title, articleURL, discussURL, summary *string
		if err := rows.Scan(&m.SourceName, &m.StoryID, &title, &articleURL, &discussURL,
			&summary, &m.Score, &m.NumComments, &m.Tags, &m.GeneratedAt); err != nil {
			return nil, fmt.Errorf("claim report: %w", err)
		}
		m.Title, m.ArticleURL, m.DiscussURL, m.Text = deref(title), deref(articleURL), deref(discussURL), deref(summary)
		out = append(out, m)
	}
	return out, rows.Err()
}

// RequeueReport hands claimed stories back for the next report: their post
// failed.
func (s *Store) RequeueReport(ctx context.Context, stories []domain.Summary) error {
	if len(stories) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, m := range stories {
		batch.Queue(`UPDATE processed_stories SET awaiting_report = true
		              WHERE source_name = $1 AND external_id = $2 AND tg_message_id IS NULL`,
			m.SourceName, m.StoryID)
	}
	if err := s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("requeue report: %w", err)
	}
	return nil
}

// SetReportPost records the report post the stories went out in and their
// numbers in it (ReportPos): a deep dive replies to that post and rebuilds
// its keyboard from ReportItems.
func (s *Store) SetReportPost(ctx context.Context, messageID int64, stories []domain.Summary) error {
	batch := &pgx.Batch{}
	for _, m := range stories {
		batch.Queue(`UPDATE processed_stories SET tg_message_id = $3, report_pos = $4, awaiting_report = false
		              WHERE source_name = $1 AND external_id = $2`,
			m.SourceName, m.StoryID, messageID, m.ReportPos)
	}
	if err := s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("set report post %d: %w", messageID, err)
	}
	return nil
}

// ReportItems lists the stories of report post messageID in their order,
// each with its deep dive's slug when it has one; empty for any other post
// (a story posted on its own, a digest).
func (s *Store) ReportItems(ctx context.Context, messageID int64) ([]domain.ReportItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT p.report_pos, p.source_name, p.external_id, COALESCE(d.slug, '')
		   FROM processed_stories p
		   LEFT JOIN digests d ON d.kind = $2 AND d.story_source = p.source_name
		                      AND d.story_external_id = p.external_id
		  WHERE p.tg_message_id = $1 AND p.report_pos IS NOT NULL
		  ORDER BY p.report_pos`, messageID, domain.DigestStory)
	if err != nil {
		return nil, fmt.Errorf("report items of %d: %w", messageID, err)
	}
	defer rows.Close()
	var out []domain.ReportItem
	for rows.Next() {
		var it domain.ReportItem
		if err := rows.Scan(&it.Pos, &it.Source, &it.ExternalID, &it.DigestSlug); err != nil {
			return nil, fmt.Errorf("report items of %d: %w", messageID, err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
