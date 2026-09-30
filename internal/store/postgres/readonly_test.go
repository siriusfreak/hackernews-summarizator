package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// TestOpenReadOnlyOnTheOldSchema builds the digests table as production has
// it before the podcast migrations, then checks that OpenReadOnly reads it
// without changing it and refuses writes.
func TestOpenReadOnlyOnTheOldSchema(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `
		CREATE TABLE digests (
			id           BIGSERIAL PRIMARY KEY,
			published_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			period_start TIMESTAMPTZ NOT NULL,
			period_end   TIMESTAMPTZ NOT NULL,
			title        TEXT,
			url          TEXT,
			slug         TEXT,
			article      TEXT NOT NULL DEFAULT '',
			sources      JSONB NOT NULL DEFAULT '[]'
		);
		INSERT INTO digests (published_at, period_start, period_end, title, url, slug, article, sources) VALUES
			(NOW() - interval '1 day', NOW() - interval '2 days', NOW() - interval '1 day', 'Старый', 'https://x/digests/old', 'old', 'Текст один', '[{"Title":"a","URL":"https://a"}]'),
			(NOW(), NOW() - interval '12 hours', NOW(), NULL, NULL, 'new', 'Текст два', '[]'),
			(NOW() + interval '1 hour', NOW(), NOW(), 'Без слага', NULL, NULL, '', '[]');
	`); err != nil {
		t.Fatalf("old schema: %v", err)
	}

	st, err := OpenReadOnly(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	newest, err := st.DigestForPodcast(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if newest.Slug != "new" || newest.Title != "" || newest.URL != "" || newest.Article != "Текст два" ||
		newest.Kind != domain.DigestDaily {
		t.Errorf("newest %+v", newest)
	}
	old, err := st.DigestForPodcast(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if old.Title != "Старый" || old.URL != "https://x/digests/old" || len(old.Sources) != 1 || old.Sources[0].URL != "https://a" ||
		old.ID == 0 || old.PublishedAt.IsZero() || old.AnnounceMessageID != 0 {
		t.Errorf("old %+v", old)
	}
	if _, err := st.DigestForPodcast(ctx, "missing"); err == nil || !strings.Contains(err.Error(), `"missing"`) {
		t.Errorf("missing slug: %v", err)
	}

	// Writes are refused by the server, not merely avoided by the code.
	_, err = st.pool.Exec(ctx, `UPDATE digests SET title = 'x'`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Errorf("write through a read-only store: %v, want SQLSTATE 25006", err)
	}
	if err := st.SetDigestAnnouncement(ctx, old.ID, 1); err == nil {
		t.Error("SetDigestAnnouncement succeeded on a read-only store")
	}

	// Nothing was migrated.
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'digests' AND column_name = 'announce_message_id'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("OpenReadOnly added announce_message_id")
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'podcasts'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("OpenReadOnly created the podcasts table")
	}
}

// TestDigestForPodcastReadsTheStory: on a migrated database the dry run sees
// a deep dive's kind and story, so it gets the story's framing.
func TestDigestForPodcastReadsTheStory(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	rw := openTestStore(t, dsn)
	saveDigest(t, rw, domain.Digest{Slug: "daily"})
	story := saveDigest(t, rw, storyDigest("story-hn-42", "hn", "42"))

	st, err := OpenReadOnly(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d, err := st.DigestForPodcast(ctx, "story-hn-42")
	if err != nil || d.ID != story || d.Kind != domain.DigestStory || d.StorySource != "hn" || d.StoryExternalID != "42" {
		t.Errorf("story digest %+v err %v", d, err)
	}
	d, err = st.DigestForPodcast(ctx, "daily")
	if err != nil || d.Kind != domain.DigestDaily || d.StorySource != "" || d.StoryExternalID != "" {
		t.Errorf("daily digest %+v err %v", d, err)
	}
}

func TestDigestForPodcastEmptyDatabase(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	openTestStore(t, dsn) // migrate: an empty but complete schema
	st, err := OpenReadOnly(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.DigestForPodcast(ctx, ""); err == nil || !strings.Contains(err.Error(), "no digest") {
		t.Errorf("err = %v", err)
	}
}

// TestStoryForDryRunOnTheOldSchema: `digestdry -story` reads a story from a
// database the research migration has not reached (no tg_message_id), and
// from a migrated one with the post id.
func TestStoryForDryRunOnTheOldSchema(t *testing.T) {
	dsn := testDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `
		CREATE TABLE processed_stories (
			source_name  TEXT NOT NULL,
			external_id  TEXT NOT NULL,
			title        TEXT,
			article_url  TEXT,
			discuss_url  TEXT,
			summary      TEXT,
			processed_at TIMESTAMPTZ DEFAULT NOW(),
			score        INTEGER NOT NULL DEFAULT 0,
			num_comments INTEGER NOT NULL DEFAULT 0,
			tags         TEXT[] NOT NULL DEFAULT '{}',
			PRIMARY KEY (source_name, external_id)
		);
		INSERT INTO processed_stories (source_name, external_id, title, article_url, discuss_url, summary, score, num_comments, tags)
		VALUES ('hackernews', '42', 'Flock', 'https://a.example/flock', 'https://news.ycombinator.com/item?id=42',
		        'Суть.', 300, 120, '{#Privacy}');
	`); err != nil {
		t.Fatalf("old schema: %v", err)
	}

	st, err := OpenReadOnly(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := st.StoryForDryRun(ctx, "hackernews", "42")
	if err != nil {
		t.Fatalf("old schema: %v", err)
	}
	if s.Title != "Flock" || s.ArticleURL != "https://a.example/flock" || s.Text != "Суть." || s.Score != 300 ||
		s.NumComments != 120 || len(s.Tags) != 1 || s.TelegramMsgID != 0 || s.GeneratedAt.IsZero() {
		t.Errorf("story %+v", s)
	}
	if _, err := st.StoryForDryRun(ctx, "hackernews", "404"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing story: %v, want store.ErrNotFound", err)
	}

	// Migrated: the post id is read.
	if _, err := conn.Exec(ctx, `ALTER TABLE processed_stories ADD COLUMN tg_message_id BIGINT;
		UPDATE processed_stories SET tg_message_id = 555`); err != nil {
		t.Fatal(err)
	}
	if s, err = st.StoryForDryRun(ctx, "hackernews", "42"); err != nil || s.TelegramMsgID != 555 {
		t.Errorf("migrated: %+v err %v", s, err)
	}
}

func TestOpenReadOnlyBadURL(t *testing.T) {
	if _, err := OpenReadOnly(context.Background(), "postgres://%zz"); err == nil {
		t.Error("bad URL accepted")
	}
}
