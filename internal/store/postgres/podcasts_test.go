package postgres

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// testDB creates a throwaway database on the server PODCAST_PG_URL points at
// and returns its URL. The test never touches the database named in the URL
// itself, so pointing it at a shared server cannot damage existing tables.
//
//	docker run -d --rm --name podcast-pg-test -e POSTGRES_PASSWORD=postgres -p 55433:5432 postgres:16-alpine
//	PODCAST_PG_URL=postgres://postgres:postgres@localhost:55433/postgres?sslmode=disable go test ./internal/store/postgres/
func testDB(t *testing.T) string {
	t.Helper()
	base := os.Getenv("PODCAST_PG_URL")
	if base == "" {
		t.Skip("PODCAST_PG_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	defer admin.Close(ctx)

	name := fmt.Sprintf("podcast_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		defer c.Close(context.Background())
		if _, err := c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse PODCAST_PG_URL: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

func openTestStore(t *testing.T, dsn string) *Store {
	t.Helper()
	st, err := NewStore(context.Background(), dsn)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// setPublishedAgo sets a digest's published_at on the database clock, the clock the queue
// compares against.
func setPublishedAgo(t *testing.T, st *Store, id int64, ago time.Duration) {
	t.Helper()
	if _, err := st.pool.Exec(context.Background(),
		`UPDATE digests SET published_at = NOW() - make_interval(secs => $2::double precision) WHERE id = $1`,
		id, ago.Seconds()); err != nil {
		t.Fatalf("set published_at: %v", err)
	}
}

func TestMigrationsIdempotentAndUpgradeLegacy(t *testing.T) {
	ctx := context.Background()
	dsn := testDB(t)

	// A deployment from before this change: digests without announce_message_id
	// and no podcasts table, holding a digest the site already serves.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE digests (
			id           BIGSERIAL PRIMARY KEY,
			published_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			period_start TIMESTAMPTZ NOT NULL,
			period_end   TIMESTAMPTZ NOT NULL,
			title        TEXT,
			url          TEXT)`,
		`ALTER TABLE digests
			ADD COLUMN slug    TEXT,
			ADD COLUMN article TEXT NOT NULL DEFAULT '',
			ADD COLUMN sources JSONB NOT NULL DEFAULT '[]'`,
		`INSERT INTO digests (period_start, period_end, title, url, slug, article)
		 VALUES (NOW() - interval '1 day', NOW(), 'Old', 'https://x/digests/old', 'old', 'text')`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("legacy schema: %v", err)
		}
	}
	conn.Close(ctx)

	st := openTestStore(t, dsn)
	for i := 0; i < 2; i++ {
		if err := migrate(ctx, st.pool); err != nil {
			t.Fatalf("migrate run %d: %v", i+2, err)
		}
	}

	d, _, _, err := st.DigestBySlug(ctx, "old")
	if err != nil {
		t.Fatalf("legacy digest unreadable after migration: %v", err)
	}
	if d.AnnounceMessageID != 0 {
		t.Errorf("legacy AnnounceMessageID = %d, want 0", d.AnnounceMessageID)
	}
	var idx bool
	if err := st.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'digests_published_at_idx')`).Scan(&idx); err != nil || !idx {
		t.Errorf("digests_published_at_idx missing (err=%v)", err)
	}
}

func TestDigestAnnouncement(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	save := func(slug string) int64 {
		id, err := st.SaveDigest(ctx, domain.Digest{
			Slug: slug, Title: "T " + slug, Article: "a", URL: "https://x/" + slug,
			PeriodStart: time.Now().Add(-time.Hour), PeriodEnd: time.Now(),
		})
		if err != nil {
			t.Fatalf("SaveDigest: %v", err)
		}
		return id
	}
	id1, id2 := save("s1"), save("s2")
	if id1 <= 0 || id2 <= id1 {
		t.Fatalf("SaveDigest ids = %d, %d; want positive and increasing", id1, id2)
	}

	d, _, _, err := st.DigestBySlug(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != id1 || d.AnnounceMessageID != 0 {
		t.Fatalf("fresh digest: id=%d announce=%d, want id=%d announce=0", d.ID, d.AnnounceMessageID, id1)
	}

	if err := st.SetDigestAnnouncement(ctx, id1, 555); err != nil {
		t.Fatalf("SetDigestAnnouncement: %v", err)
	}
	d, _, _, _ = st.DigestBySlug(ctx, "s1")
	if d.AnnounceMessageID != 555 {
		t.Errorf("AnnounceMessageID = %d, want 555", d.AnnounceMessageID)
	}
	if list, _, err := st.ListDigests(ctx, 10, 0); err != nil || len(list) != 2 {
		t.Fatalf("ListDigests = %d items, err %v", len(list), err)
	}

	// Zero means "unknown" and is stored as NULL.
	if err := st.SetDigestAnnouncement(ctx, id1, 0); err != nil {
		t.Fatal(err)
	}
	var isNull bool
	if err := st.pool.QueryRow(ctx, `SELECT announce_message_id IS NULL FROM digests WHERE id = $1`, id1).Scan(&isNull); err != nil || !isNull {
		t.Errorf("announce_message_id after 0: null=%v err=%v", isNull, err)
	}

	if err := st.SetDigestAnnouncement(ctx, id2+1000, 1); err == nil {
		t.Error("SetDigestAnnouncement on a missing digest: want error")
	}

	// LastDigestAt keeps its meaning: the newest published_at over all digests.
	setPublishedAgo(t, st, id1, time.Minute)
	setPublishedAgo(t, st, id2, 2*time.Hour)
	last, ok, err := st.LastDigestAt(ctx)
	if err != nil || !ok {
		t.Fatalf("LastDigestAt: ok=%v err=%v", ok, err)
	}
	if age := time.Since(last); age < 30*time.Second || age > 5*time.Minute {
		t.Errorf("LastDigestAt is %v old, want ~1m (the newest digest)", age)
	}
}

func TestPodcastQueue(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	type fixture struct {
		ago       time.Duration
		announced bool
		noSlug    bool
		podcast   *domain.Podcast
		next      time.Time // next_attempt_at for podcast
	}
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Minute)
	fixtures := map[string]fixture{
		"announced-no-row":   {ago: 3 * time.Hour, announced: true},
		"backoff":            {ago: 1 * time.Hour, announced: true, podcast: &domain.Podcast{Status: domain.PodcastPending, Attempts: 1}, next: future},
		"unannounced-old":    {ago: 2 * time.Hour},
		"unannounced-fresh":  {ago: 5 * time.Minute},
		"beyond-lookback":    {ago: 20 * time.Hour, announced: true},
		"published":          {ago: 6 * time.Hour, announced: true, podcast: &domain.Podcast{Status: domain.PodcastPublished, FileName: "p.mp3", TelegramMsgID: 9}, next: past},
		"failed":             {ago: 7 * time.Hour, announced: true, podcast: &domain.Podcast{Status: domain.PodcastFailed, Attempts: 4}, next: past},
		"rendered-due":       {ago: 4 * time.Hour, announced: true, podcast: &domain.Podcast{Status: domain.PodcastRendered, FileName: "hn-digest-r.mp3", DurationSec: 812, SizeBytes: 6512345, Script: "Марина: привет"}, next: past},
		"pending-due":        {ago: 90 * time.Minute, announced: true, podcast: &domain.Podcast{Status: domain.PodcastPending, Attempts: 2, LastError: "tts down"}, next: past},
		"legacy-null-slug":   {ago: 3 * time.Hour, announced: true, noSlug: true},
		"unannounced-future": {ago: 3 * time.Hour, podcast: &domain.Podcast{Status: domain.PodcastPending}, next: future},
	}
	ids := map[string]int64{}
	names := map[int64]string{}
	for name, f := range fixtures {
		id, err := st.SaveDigest(ctx, domain.Digest{
			Slug: name, Title: "T " + name, Article: "a", URL: "https://x/" + name,
			PeriodStart: time.Now().Add(-time.Hour), PeriodEnd: time.Now(),
		})
		if err != nil {
			t.Fatalf("SaveDigest %s: %v", name, err)
		}
		ids[name], names[id] = id, name
		setPublishedAgo(t, st, id, f.ago)
		if f.announced {
			if err := st.SetDigestAnnouncement(ctx, id, 1000+id); err != nil {
				t.Fatal(err)
			}
		}
		if f.noSlug {
			if _, err := st.pool.Exec(ctx, `UPDATE digests SET slug = NULL WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		if f.podcast != nil {
			p := *f.podcast
			p.DigestID = id
			if err := st.SavePodcast(ctx, p, f.next); err != nil {
				t.Fatalf("SavePodcast %s: %v", name, err)
			}
		}
	}

	since := time.Now().Add(-12 * time.Hour)
	queueNames := func(jobs []store.PodcastJob) []string {
		var out []string
		for _, j := range jobs {
			out = append(out, names[j.Digest.ID])
		}
		return out
	}

	cases := []struct {
		name  string
		grace time.Duration
		limit int
		want  []string
	}{
		{"oldest first, grace 30m", 30 * time.Minute, 0, []string{"rendered-due", "announced-no-row", "unannounced-old", "pending-due"}},
		{"limit", 30 * time.Minute, 2, []string{"rendered-due", "announced-no-row"}},
		{"zero grace admits fresh unannounced", 0, 0, []string{"rendered-due", "announced-no-row", "unannounced-old", "pending-due", "unannounced-fresh"}},
		{"long grace holds back every unannounced", 3 * time.Hour, 0, []string{"rendered-due", "announced-no-row", "pending-due"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs, err := st.PodcastQueue(ctx, since, tc.grace, tc.limit)
			if err != nil {
				t.Fatalf("PodcastQueue: %v", err)
			}
			got := queueNames(jobs)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("queue = %v\n want %v", got, tc.want)
			}
		})
	}

	jobs, err := st.PodcastQueue(ctx, since, 30*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, j := range jobs {
		byName[names[j.Digest.ID]] = i
	}

	fresh := jobs[byName["announced-no-row"]]
	if fresh.Exists || fresh.Podcast.Status != domain.PodcastPending || fresh.Podcast.DigestID != ids["announced-no-row"] {
		t.Errorf("no-row job = %+v, want Exists=false, pending, DigestID set", fresh)
	}
	if fresh.Digest.Slug != "announced-no-row" || fresh.Digest.Title != "T announced-no-row" ||
		fresh.Digest.AnnounceMessageID != 1000+ids["announced-no-row"] || fresh.Digest.PublishedAt.IsZero() {
		t.Errorf("no-row job digest = %+v", fresh.Digest)
	}

	r := jobs[byName["rendered-due"]]
	if !r.Exists || r.Podcast.Status != domain.PodcastRendered || r.Podcast.FileName != "hn-digest-r.mp3" ||
		r.Podcast.DurationSec != 812 || r.Podcast.SizeBytes != 6512345 || r.Podcast.Script != "Марина: привет" ||
		r.Podcast.UpdatedAt.IsZero() {
		t.Errorf("rendered job podcast = %+v", r.Podcast)
	}

	pd := jobs[byName["pending-due"]]
	if pd.Podcast.Attempts != 2 || pd.Podcast.LastError != "tts down" {
		t.Errorf("pending job podcast = %+v", pd.Podcast)
	}

	un := jobs[byName["unannounced-old"]]
	if un.Digest.AnnounceMessageID != 0 {
		t.Errorf("unannounced AnnounceMessageID = %d, want 0", un.Digest.AnnounceMessageID)
	}

	// A narrower lookback drops the older digests.
	jobs, err = st.PodcastQueue(ctx, time.Now().Add(-150*time.Minute), 30*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := queueNames(jobs); strings.Join(got, ",") != "unannounced-old,pending-due" {
		t.Errorf("2.5h lookback queue = %v", got)
	}
}

func TestSavePodcastAndDigestPodcast(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	id, err := st.SaveDigest(ctx, domain.Digest{Slug: "d", Title: "T", Article: "a", URL: "u",
		PeriodStart: time.Now().Add(-time.Hour), PeriodEnd: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetDigestAnnouncement(ctx, id, 77); err != nil {
		t.Fatal(err)
	}

	// Nothing rendered yet: the site shows no player.
	if _, ok, err := st.DigestPodcast(ctx, id); err != nil || ok {
		t.Fatalf("DigestPodcast before any row: ok=%v err=%v", ok, err)
	}

	// Pending with a failure; zero nextAttemptAt means "due now".
	longErr := "ffmpeg: \x00bad\xffbyte " + strings.Repeat("я", 3000)
	if err := st.SavePodcast(ctx, domain.Podcast{DigestID: id, Attempts: 1, LastError: longErr}, time.Time{}); err != nil {
		t.Fatalf("SavePodcast pending: %v", err)
	}
	var status, lastErr string
	var tgNull, due bool
	var created1, updated1 time.Time
	if err := st.pool.QueryRow(ctx,
		`SELECT status, last_error, tg_message_id IS NULL, next_attempt_at <= NOW(), created_at, updated_at
		   FROM podcasts WHERE digest_id = $1`, id).Scan(&status, &lastErr, &tgNull, &due, &created1, &updated1); err != nil {
		t.Fatal(err)
	}
	if status != domain.PodcastPending || !tgNull || !due {
		t.Errorf("pending row: status=%q tgNull=%v due=%v", status, tgNull, due)
	}
	if strings.ContainsRune(lastErr, 0) || !strings.HasPrefix(lastErr, "ffmpeg: bad�byte") ||
		len([]rune(lastErr)) > maxLastErrorRunes+1 {
		t.Errorf("last_error not sanitized/truncated: %d runes, prefix %q", len([]rune(lastErr)), lastErr[:20])
	}
	if _, ok, _ := st.DigestPodcast(ctx, id); ok {
		t.Error("DigestPodcast with no file: want ok=false")
	}

	// Upsert to rendered.
	time.Sleep(10 * time.Millisecond)
	rendered := domain.Podcast{DigestID: id, Status: domain.PodcastRendered, FileName: "hn-digest-d.mp3",
		DurationSec: 812, SizeBytes: 6512345, Script: "Марина: привет\nОлег: здравствуйте"}
	if err := st.SavePodcast(ctx, rendered, time.Time{}); err != nil {
		t.Fatalf("SavePodcast rendered: %v", err)
	}
	p, ok, err := st.DigestPodcast(ctx, id)
	if err != nil || !ok {
		t.Fatalf("DigestPodcast rendered: ok=%v err=%v", ok, err)
	}
	if p.DigestID != id || p.Status != domain.PodcastRendered || p.FileName != "hn-digest-d.mp3" ||
		p.DurationSec != 812 || p.SizeBytes != 6512345 || p.Attempts != 0 || p.LastError != "" || p.Script != "" {
		t.Errorf("DigestPodcast = %+v", p)
	}
	if !p.UpdatedAt.After(updated1) {
		t.Errorf("updated_at did not advance: %v -> %v", updated1, p.UpdatedAt)
	}
	var created2 time.Time
	var count int
	_ = st.pool.QueryRow(ctx, `SELECT created_at, (SELECT count(*) FROM podcasts) FROM podcasts WHERE digest_id = $1`, id).Scan(&created2, &count)
	if !created2.Equal(created1) || count != 1 {
		t.Errorf("upsert must keep one row and created_at: count=%d created %v -> %v", count, created1, created2)
	}

	// Backoff: a future next_attempt_at keeps it out of the queue.
	if err := st.SavePodcast(ctx, domain.Podcast{DigestID: id, Status: domain.PodcastRendered, Attempts: 1,
		FileName: "hn-digest-d.mp3", LastError: "telegram 502"}, time.Now().Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), time.Minute, 0); err != nil || len(jobs) != 0 {
		t.Errorf("queue during backoff = %d jobs, err %v; want 0", len(jobs), err)
	}

	// Published: telegram id stored; still playable on the site; out of the queue.
	if err := st.SavePodcast(ctx, domain.Podcast{DigestID: id, Status: domain.PodcastPublished,
		FileName: "hn-digest-d.mp3", DurationSec: 812, SizeBytes: 6512345, TelegramMsgID: 4242}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	p, ok, err = st.DigestPodcast(ctx, id)
	if err != nil || !ok || p.TelegramMsgID != 4242 || p.Status != domain.PodcastPublished {
		t.Errorf("published DigestPodcast = %+v ok=%v err=%v", p, ok, err)
	}
	if jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), time.Minute, 0); err != nil || len(jobs) != 0 {
		t.Errorf("queue after publish = %d jobs, err %v; want 0", len(jobs), err)
	}

	if err := st.SavePodcast(ctx, domain.Podcast{DigestID: id, Status: "bogus"}, time.Time{}); err == nil {
		t.Error("SavePodcast with unknown status: want error")
	}
	if err := st.SavePodcast(ctx, domain.Podcast{DigestID: id + 999}, time.Time{}); err == nil {
		t.Error("SavePodcast for a missing digest: want foreign-key error")
	}
	if _, ok, err := st.DigestPodcast(ctx, id+999); err != nil || ok {
		t.Errorf("DigestPodcast for unknown digest: ok=%v err=%v", ok, err)
	}

	// Deleting a digest takes its podcast row with it.
	if _, err := st.pool.Exec(ctx, `DELETE FROM digests WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM podcasts`).Scan(&count)
	if count != 0 {
		t.Errorf("podcast rows after digest delete = %d, want 0", count)
	}
}
