package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// addStory records a feed item as the orchestrator does, with its channel
// post id (0 = unknown).
func addStory(t *testing.T, st *Store, source, id string, tgMsg int64) {
	t.Helper()
	if err := st.MarkProcessed(context.Background(), domain.Summary{
		StoryID: id, SourceName: source, Title: "Story " + id, ArticleURL: "https://a/" + id,
		DiscussURL: "https://hn/" + id, Text: "summary " + id, Tags: []string{"go"},
		GeneratedAt: time.Now(), TelegramMsgID: tgMsg,
	}); err != nil {
		t.Fatalf("MarkProcessed %s: %v", id, err)
	}
}

func saveDigest(t *testing.T, st *Store, d domain.Digest) int64 {
	t.Helper()
	if d.Title == "" {
		d.Title = "T " + d.Slug
	}
	if d.Article == "" {
		d.Article = "article"
	}
	if d.URL == "" {
		d.URL = "https://x/digests/" + d.Slug
	}
	if d.PeriodStart.IsZero() {
		d.PeriodStart, d.PeriodEnd = time.Now().Add(-time.Hour), time.Now()
	}
	id, err := st.SaveDigest(context.Background(), d)
	if err != nil {
		t.Fatalf("SaveDigest %s: %v", d.Slug, err)
	}
	return id
}

func storyDigest(slug, source, id string) domain.Digest {
	return domain.Digest{Slug: slug, Kind: domain.DigestStory, StorySource: source, StoryExternalID: id}
}

// TestResearchMigrationUpgradesPhaseOne starts from the schema production has
// before this change (the podcast build: no kinds, no post ids, no research
// tables) with data in it, and checks the migration keeps every row readable
// as before, runs twice, and leaves the podcast queue's seed alone.
func TestResearchMigrationUpgradesPhaseOne(t *testing.T) {
	ctx := context.Background()
	dsn := testDB(t)
	st := openTestStore(t, dsn)

	// Back to the phase-1 schema.
	for _, q := range []string{
		`DROP TABLE research_request_log`,
		`DROP TABLE research_requests`,
		`DROP INDEX ` + storyDigestIndex,
		`ALTER TABLE digests DROP COLUMN kind, DROP COLUMN story_source, DROP COLUMN story_external_id`,
		`ALTER TABLE processed_stories DROP COLUMN tg_message_id`,
		`INSERT INTO processed_stories (source_name, external_id, title, article_url, discuss_url, summary, processed_at)
		 VALUES ('hn', '1', 'Old story', 'https://a/1', 'https://hn/1', 'text', NOW() - interval '2 days')`,
		`INSERT INTO digests (period_start, period_end, title, url, slug, article, published_at, announce_message_id)
		 VALUES (NOW() - interval '2 days', NOW() - interval '1 day', 'Old', 'https://x/digests/old', 'old', 'a',
		         NOW() - interval '1 day', 10),
		        (NOW() - interval '1 day', NOW(), 'New', 'https://x/digests/new', 'new', 'a', NOW() - interval '1 hour', 11)`,
		`INSERT INTO podcasts (digest_id, status, last_error)
		 SELECT id, 'failed', 'seeded' FROM digests WHERE slug = 'old'`,
		// Production's size: ~6k stories and 100+ digests (these older
		// than the two above, and outside the podcast lookback).
		`INSERT INTO processed_stories (source_name, external_id, title, article_url, discuss_url, summary, processed_at)
		 SELECT 'hn', 'bulk-' || i, 'Story ' || i, 'https://a/' || i, 'https://hn/' || i, repeat('текст ', 200),
		        NOW() - interval '3 days' - make_interval(mins => i)
		   FROM generate_series(1, 6000) AS i`,
		`INSERT INTO digests (period_start, period_end, title, url, slug, article, published_at)
		 SELECT NOW() - interval '1 year', NOW() - interval '1 year', 'D' || i, 'https://x/' || i, 'bulk-' || i,
		        repeat('статья ', 1500), NOW() - interval '3 days' - make_interval(hours => 12 * i)
		   FROM generate_series(1, 120) AS i`,
		`INSERT INTO podcasts (digest_id, status, last_error)
		 SELECT id, 'failed', 'seeded' FROM digests WHERE slug LIKE 'bulk-%'`,
	} {
		if _, err := st.pool.Exec(ctx, q); err != nil {
			t.Fatalf("phase-1 schema: %s: %v", q, err)
		}
	}

	for i := range 2 {
		began := time.Now()
		if err := migrate(ctx, st.pool); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
		t.Logf("migrate run %d took %v", i+1, time.Since(began).Round(time.Millisecond))
	}
	var daily, stories int
	if err := st.pool.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM digests WHERE kind = 'daily'), (SELECT count(*) FROM processed_stories WHERE tg_message_id IS NULL)`).
		Scan(&daily, &stories); err != nil || daily != 122 || stories != 6001 {
		t.Errorf("after the migration: %d daily digests, %d stories without a post id (err %v); want 122 and 6001", daily, stories, err)
	}

	old, prev, next, err := st.DigestBySlug(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if old.Kind != domain.DigestDaily || old.StorySource != "" || old.StoryExternalID != "" || old.AnnounceMessageID != 10 {
		t.Errorf("existing digest after the migration: %+v", old)
	}
	if prev == nil || prev.Slug != "bulk-1" || next == nil || next.Slug != "new" {
		t.Errorf("neighbours of the old digest: %v %v", prev, next)
	}
	list, total, err := st.ListDigests(ctx, 10, 0)
	if err != nil || total != 122 || len(list) != 10 || list[0].Slug != "new" || list[1].Slug != "old" {
		t.Errorf("archive after the migration: %d of %d, err %v", len(list), total, err)
	}
	last, ok, err := st.LastDigestAt(ctx)
	if err != nil || !ok || time.Since(last) > 2*time.Hour {
		t.Errorf("LastDigestAt after the migration: %v ok=%v err=%v", last, ok, err)
	}
	story, err := st.StoryByID(ctx, "hn", "1")
	if err != nil || story.Title != "Old story" || story.TelegramMsgID != 0 {
		t.Errorf("existing story: %+v err %v", story, err)
	}

	// The podcast rows are as they were: the seed is not re-run, and the
	// newer digest is still the queue's to take.
	var rows int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM podcasts`).Scan(&rows)
	if rows != 121 {
		t.Errorf("podcast rows after the migration: %d, want the 121 there were", rows)
	}
	jobs, err := st.PodcastQueue(ctx, time.Now().Add(-12*time.Hour), time.Minute, 0)
	if err != nil || len(jobs) != 1 || jobs[0].Digest.Slug != "new" || jobs[0].Digest.Kind != domain.DigestDaily {
		t.Errorf("podcast queue after the migration: %+v err %v", jobs, err)
	}

	// The new tables work at once.
	if _, outcome, err := st.RequestResearch(ctx, "hn", "1", domain.ResearchViaSite, 0, 10, 3, 0); err != nil || outcome != domain.ResearchCreated {
		t.Errorf("first request after the migration: %v err %v", outcome, err)
	}
}

func TestSaveDigestKinds(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	dailyID := saveDigest(t, st, domain.Digest{Slug: "daily"}) // Kind "" = daily
	explicit := saveDigest(t, st, domain.Digest{Slug: "daily-2", Kind: domain.DigestDaily})
	storyID := saveDigest(t, st, storyDigest("story-hn-42", "hn", "42"))

	for _, tc := range []struct {
		slug    string
		want    domain.Digest
		wantErr bool
	}{
		{"daily", domain.Digest{ID: dailyID, Kind: domain.DigestDaily}, false},
		{"daily-2", domain.Digest{ID: explicit, Kind: domain.DigestDaily}, false},
		{"story-hn-42", domain.Digest{ID: storyID, Kind: domain.DigestStory, StorySource: "hn", StoryExternalID: "42"}, false},
	} {
		d, _, _, err := st.DigestBySlug(ctx, tc.slug)
		if err != nil {
			t.Fatalf("DigestBySlug %s: %v", tc.slug, err)
		}
		if d.ID != tc.want.ID || d.Kind != tc.want.Kind || d.StorySource != tc.want.StorySource ||
			d.StoryExternalID != tc.want.StoryExternalID {
			t.Errorf("%s = %+v, want %+v", tc.slug, d, tc.want)
		}
	}

	for name, d := range map[string]domain.Digest{
		"story without source":    {Slug: "s1", Kind: domain.DigestStory, StoryExternalID: "1"},
		"story without id":        {Slug: "s2", Kind: domain.DigestStory, StorySource: "hn"},
		"daily naming a story":    {Slug: "s3", StorySource: "hn", StoryExternalID: "1"},
		"unknown kind":            {Slug: "s4", Kind: "weekly"},
		"second daily, same slug": {Slug: "daily"},
	} {
		d.PeriodStart, d.PeriodEnd = time.Now(), time.Now()
		if _, err := st.SaveDigest(ctx, d); err == nil {
			t.Errorf("%s: saved, want an error", name)
		} else if errors.Is(err, store.ErrStoryDigestExists) {
			t.Errorf("%s: %v, not a duplicate story", name, err)
		}
	}

	// One deep dive per story, whatever its slug.
	dup := storyDigest("story-hn-42-again", "hn", "42")
	dup.PeriodStart, dup.PeriodEnd = time.Now(), time.Now()
	if _, err := st.SaveDigest(ctx, dup); !errors.Is(err, store.ErrStoryDigestExists) {
		t.Errorf("second deep dive of a story: err=%v, want ErrStoryDigestExists", err)
	}
	// Another source with the same id is another story.
	saveDigest(t, st, storyDigest("story-lobsters-42", "lobsters", "42"))

	d, ok, err := st.StoryResearchDigest(ctx, "hn", "42")
	if err != nil || !ok || d.ID != storyID || d.Slug != "story-hn-42" || !d.IsStory() {
		t.Errorf("StoryResearchDigest = %+v ok=%v err=%v", d, ok, err)
	}
	if _, ok, err := st.StoryResearchDigest(ctx, "hn", "43"); err != nil || ok {
		t.Errorf("StoryResearchDigest of a story without one: ok=%v err=%v", ok, err)
	}
}

// TestStoryDigestsStayOutOfTheDailySequence: the archive, the prev/next
// links and the schedule's last-run time only know the daily digests.
func TestStoryDigestsStayOutOfTheDailySequence(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	first := saveDigest(t, st, domain.Digest{Slug: "2026-09-29"})
	story := saveDigest(t, st, storyDigest("story-hn-1", "hn", "1"))
	second := saveDigest(t, st, domain.Digest{Slug: "2026-09-30"})
	setPublishedAgo(t, st, first, 30*time.Hour)
	setPublishedAgo(t, st, story, 20*time.Hour) // between the two dailies
	setPublishedAgo(t, st, second, 10*time.Hour)

	list, total, err := st.ListDigests(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, d := range list {
		slugs = append(slugs, d.Slug)
	}
	if total != 2 || strings.Join(slugs, ",") != "2026-09-30,2026-09-29" {
		t.Errorf("archive = %v (total %d), want the two dailies", slugs, total)
	}

	_, prev, next, err := st.DigestBySlug(ctx, "2026-09-29")
	if err != nil || prev != nil || next == nil || next.Slug != "2026-09-30" {
		t.Errorf("first daily's neighbours: prev %v next %v err %v; want next = the second daily", prev, next, err)
	}
	_, prev, next, err = st.DigestBySlug(ctx, "2026-09-30")
	if err != nil || next != nil || prev == nil || prev.Slug != "2026-09-29" {
		t.Errorf("second daily's neighbours: prev %v next %v err %v; want prev = the first daily", prev, next, err)
	}
	d, prev, next, err := st.DigestBySlug(ctx, "story-hn-1")
	if err != nil || prev != nil || next != nil || d.ID != story {
		t.Errorf("story digest: id %d prev %v next %v err %v; want no neighbours", d.ID, prev, next, err)
	}

	// A deep dive published ten minutes before a scheduled run must not
	// make it skip: LastDigestAt stays at the newest daily.
	setPublishedAgo(t, st, story, 10*time.Minute)
	last, ok, err := st.LastDigestAt(ctx)
	if err != nil || !ok {
		t.Fatalf("LastDigestAt: ok=%v err=%v", ok, err)
	}
	if age := time.Since(last); age < 9*time.Hour || age > 11*time.Hour {
		t.Errorf("LastDigestAt is %v old, want ~10h (the newest daily, not the 10-minute-old deep dive)", age.Round(time.Minute))
	}

	// With only deep dives there is no last digest.
	empty := openTestStore(t, testDB(t))
	saveDigest(t, empty, storyDigest("story-hn-2", "hn", "2"))
	if _, ok, err := empty.LastDigestAt(ctx); err != nil || ok {
		t.Errorf("LastDigestAt with only a deep dive: ok=%v err=%v, want none", ok, err)
	}
}

func TestStoryTelegramMessageID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	addStory(t, st, "hn", "1", 4242)
	addStory(t, st, "hn", "2", 0)

	s, err := st.StoryByID(ctx, "hn", "1")
	if err != nil || s.TelegramMsgID != 4242 || s.Title != "Story 1" || s.Text != "summary 1" || len(s.Tags) != 1 {
		t.Errorf("story with a post: %+v err %v", s, err)
	}
	s, err = st.StoryByID(ctx, "hn", "2")
	if err != nil || s.TelegramMsgID != 0 {
		t.Errorf("story without a post: %+v err %v", s, err)
	}
	var isNull bool
	if err := st.pool.QueryRow(ctx, `SELECT tg_message_id IS NULL FROM processed_stories WHERE external_id = '2'`).Scan(&isNull); err != nil || !isNull {
		t.Errorf("0 stored as NULL: %v err %v", isNull, err)
	}

	// A summary without tags (the model skipped the tag line) is recorded
	// with none, not refused after its post went out.
	if err := st.MarkProcessed(ctx, domain.Summary{StoryID: "3", SourceName: "hn", Title: "No tags",
		ArticleURL: "a", DiscussURL: "d", Text: "t", GeneratedAt: time.Now(), TelegramMsgID: 9}); err != nil {
		t.Fatalf("MarkProcessed without tags: %v", err)
	}
	if s, err := st.StoryByID(ctx, "hn", "3"); err != nil || s.Tags == nil || len(s.Tags) != 0 || s.TelegramMsgID != 9 {
		t.Errorf("story without tags: %+v err %v", s, err)
	}

	_, err = st.StoryByID(ctx, "hn", "404")
	if !errors.Is(err, store.ErrNotFound) || !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("missing story: err=%v, want ErrNotFound and pgx.ErrNoRows", err)
	}
}

// TestPodcastQueueTakesStoryDigests: a deep dive gets its episode through the
// same queue; one whose story has no channel post is not held back for an
// announcement that will never come.
func TestPodcastQueueTakesStoryDigests(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	addStory(t, st, "hn", "posted", 100)
	addStory(t, st, "hn", "siteonly", 0)
	posted := saveDigest(t, st, storyDigest("story-hn-posted", "hn", "posted"))
	siteOnly := saveDigest(t, st, storyDigest("story-hn-siteonly", "hn", "siteonly"))
	daily := saveDigest(t, st, domain.Digest{Slug: "daily"})
	for _, id := range []int64{posted, siteOnly, daily} {
		setPublishedAgo(t, st, id, time.Minute)
	}

	queue := func() map[int64]store.PodcastJob {
		t.Helper()
		jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), 15*time.Minute, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64]store.PodcastJob{}
		for _, j := range jobs {
			out[j.Digest.ID] = j
		}
		return out
	}

	q := queue()
	if len(q) != 1 {
		t.Errorf("queue within the grace has %d jobs, want only the site-only deep dive", len(q))
	}
	j, ok := q[siteOnly]
	if !ok || j.Digest.Kind != domain.DigestStory || j.Digest.StorySource != "hn" || j.Digest.StoryExternalID != "siteonly" {
		t.Errorf("site-only deep dive job: %+v ok=%v", j, ok)
	}

	// The announcement under the story's post lands: its deep dive is due too.
	if err := st.SetDigestAnnouncement(ctx, posted, 555); err != nil {
		t.Fatal(err)
	}
	q = queue()
	if _, ok := q[posted]; !ok || len(q) != 2 {
		t.Errorf("after the announcement: %d jobs, posted in=%v", len(q), ok)
	}
	if q[posted].Digest.AnnounceMessageID != 555 {
		t.Errorf("announcement id %d, want 555", q[posted].Digest.AnnounceMessageID)
	}

	// And it is claimed like any digest.
	if p := claim(t, st, siteOnly); p.DigestID != siteOnly || p.Status != domain.PodcastPending {
		t.Errorf("claim of a deep dive: %+v", p)
	}
}

// TestPodcastQueueDailyFirst: deep dives stored just before the daily run
// must not hold its episode back; a due daily digest comes first whatever
// its age.
func TestPodcastQueueDailyFirst(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))

	addStory(t, st, "hn", "a", 0)
	addStory(t, st, "hn", "b", 0)
	older := saveDigest(t, st, storyDigest("story-hn-a", "hn", "a"))
	newer := saveDigest(t, st, storyDigest("story-hn-b", "hn", "b"))
	daily := saveDigest(t, st, domain.Digest{Slug: "daily"})
	setPublishedAgo(t, st, older, 40*time.Minute)
	setPublishedAgo(t, st, newer, 30*time.Minute)
	setPublishedAgo(t, st, daily, 20*time.Minute)
	if err := st.SetDigestAnnouncement(ctx, daily, 700); err != nil {
		t.Fatal(err)
	}

	jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), 15*time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Digest.ID != daily {
		t.Fatalf("first job %+v, want the daily digest %d", jobs, daily)
	}
	all, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), 15*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []int64
	for _, j := range all {
		order = append(order, j.Digest.ID)
	}
	if want := []int64{daily, older, newer}; !slices.Equal(order, want) {
		t.Errorf("queue order %v, want %v (daily, then deep dives oldest first)", order, want)
	}
}

func TestRequestResearch(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	for i := 1; i <= 6; i++ {
		addStory(t, st, "hn", fmt.Sprint(i), int64(i))
	}
	const user, other = int64(7001), int64(7002)
	logRows := func() int {
		t.Helper()
		var n int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM research_request_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	request := func(id, via string, requester int64, daily, perUser int, want domain.ResearchOutcome) domain.ResearchRequest {
		t.Helper()
		r, got, err := st.RequestResearch(ctx, "hn", id, via, requester, daily, perUser, 0)
		if err != nil {
			t.Fatalf("RequestResearch %s: %v", id, err)
		}
		if got != want {
			t.Fatalf("RequestResearch %s by %d = %v, want %v", id, requester, got, want)
		}
		return r
	}

	// Unknown story: nothing recorded, nothing counted.
	r, outcome, err := st.RequestResearch(ctx, "hn", "404", domain.ResearchViaSite, 0, 10, 3, 0)
	if err != nil || outcome != domain.ResearchUnknownStory || r.Source != "" {
		t.Errorf("unknown story: %+v %v err %v", r, outcome, err)
	}
	if _, ok, _ := st.ResearchFor(ctx, "hn", "404"); ok || logRows() != 0 {
		t.Error("an unknown story's request was recorded")
	}
	if _, _, err := st.RequestResearch(ctx, "hn", "1", "email", 0, 10, 3, 0); err == nil {
		t.Error("unknown channel accepted")
	}

	// Created, then idempotent.
	r = request("1", domain.ResearchViaTelegram, user, 10, 3, domain.ResearchCreated)
	if r.Source != "hn" || r.ExternalID != "1" || r.Status != domain.ResearchQueued || r.RequestedVia != domain.ResearchViaTelegram ||
		r.RequesterID != user || r.Attempts != 0 || r.DigestID != 0 || r.DigestSlug != "" || r.RequestedAt.IsZero() || r.UpdatedAt.IsZero() {
		t.Errorf("created request = %+v", r)
	}
	again := request("1", domain.ResearchViaSite, 0, 10, 3, domain.ResearchExisting)
	if again.RequestedVia != domain.ResearchViaTelegram || again.RequesterID != user || !again.RequestedAt.Equal(r.RequestedAt) {
		t.Errorf("a repeated press changed the request: %+v", again)
	}
	if logRows() != 1 {
		t.Errorf("log rows = %d, want 1: a repeated press costs nothing", logRows())
	}
	got, ok, err := st.ResearchFor(ctx, "hn", "1")
	if err != nil || !ok || got.Status != domain.ResearchQueued || got.RequesterID != user {
		t.Errorf("ResearchFor = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := st.ResearchFor(ctx, "hn", "2"); err != nil || ok {
		t.Errorf("ResearchFor a story nobody asked about: ok=%v err=%v", ok, err)
	}

	// Per-user cap: the user has 1 of 3; two more pass, the fourth does not;
	// another user and the site are not held by it.
	request("2", domain.ResearchViaTelegram, user, 10, 3, domain.ResearchCreated)
	request("3", domain.ResearchViaTelegram, user, 10, 3, domain.ResearchCreated)
	if r := request("4", domain.ResearchViaTelegram, user, 10, 3, domain.ResearchUserLimited); r.Source != "" {
		t.Errorf("a limited request returned %+v", r)
	}
	if _, ok, _ := st.ResearchFor(ctx, "hn", "4"); ok {
		t.Error("a user-limited request was recorded")
	}
	// Existing requests are reported even to a user over the cap.
	request("1", domain.ResearchViaTelegram, user, 10, 3, domain.ResearchExisting)
	request("4", domain.ResearchViaTelegram, other, 10, 3, domain.ResearchCreated)
	request("5", domain.ResearchViaSite, 0, 10, 1, domain.ResearchCreated) // no user on the site

	// Global cap: 5 requests in the window.
	request("6", domain.ResearchViaTelegram, other, 5, 3, domain.ResearchLimited)
	request("6", domain.ResearchViaSite, 0, 5, 3, domain.ResearchLimited)
	request("6", domain.ResearchViaSite, 0, 0, 0, domain.ResearchCreated) // <= 0: no cap
	if logRows() != 6 {
		t.Errorf("log rows = %d, want 6", logRows())
	}

	// The window rolls: requests older than 24 h no longer count.
	if _, err := st.pool.Exec(ctx, `UPDATE research_request_log SET created_at = NOW() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	addStory(t, st, "hn", "7", 0)
	request("7", domain.ResearchViaTelegram, user, 1, 1, domain.ResearchCreated)
}

// TestRequestResearchAfterFailure: a failed request is reported as it is for
// an hour, then a press queues it again as a new request that counts.
func TestRequestResearchAfterFailure(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	addStory(t, st, "hn", "1", 0)
	addStory(t, st, "hn", "2", 0)

	if _, o, err := st.RequestResearch(ctx, "hn", "1", domain.ResearchViaTelegram, 1, 10, 3, 0); err != nil || o != domain.ResearchCreated {
		t.Fatalf("request: %v %v", o, err)
	}
	c, ok, err := st.ClaimResearch(ctx, time.Hour)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if err := st.FailResearch(ctx, "hn", "1", "writer: 500", false, 0); err != nil {
		t.Fatal(err)
	}

	r, o, err := st.RequestResearch(ctx, "hn", "1", domain.ResearchViaSite, 0, 10, 3, 0)
	if err != nil || o != domain.ResearchExisting || r.Status != domain.ResearchFailed || r.LastError != "writer: 500" || r.Attempts != c.Attempts {
		t.Errorf("fresh failure: %+v %v err %v; want it reported as it is", r, o, err)
	}

	if _, err := st.pool.Exec(ctx, `UPDATE research_requests SET updated_at = NOW() - interval '61 minutes'`); err != nil {
		t.Fatal(err)
	}
	// It counts against the caps again: with one request in the window a
	// cap of 1 refuses it, and the story is left failed.
	if _, o, err := st.RequestResearch(ctx, "hn", "1", domain.ResearchViaSite, 0, 1, 3, 0); err != nil || o != domain.ResearchLimited {
		t.Errorf("re-queue at the cap: %v err %v, want Limited", o, err)
	}
	if r, _, _ := st.ResearchFor(ctx, "hn", "1"); r.Status != domain.ResearchFailed {
		t.Errorf("a refused re-queue changed the row: %+v", r)
	}
	r, o, err = st.RequestResearch(ctx, "hn", "1", domain.ResearchViaTelegram, 99, 10, 3, 0)
	if err != nil || o != domain.ResearchCreated {
		t.Fatalf("re-queue: %v err %v", o, err)
	}
	if r.Status != domain.ResearchQueued || r.Attempts != 0 || r.LastError != "" || r.RequestedVia != domain.ResearchViaTelegram ||
		r.RequesterID != 99 || time.Since(r.RequestedAt) > time.Minute {
		t.Errorf("re-queued request = %+v", r)
	}
	var n int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM research_request_log WHERE external_id = '1'`).Scan(&n)
	if n != 2 {
		t.Errorf("log rows of the story = %d, want 2: the re-queue counts again", n)
	}
	if c, ok, err := st.ClaimResearch(ctx, time.Hour); err != nil || !ok || c.ExternalID != "1" || c.Attempts != 1 {
		t.Errorf("claim of the re-queued request: %+v ok=%v err=%v", c, ok, err)
	}
}

// TestRequestResearchCapsAreAtomic races presses the way a busy channel does:
// the caps hold exactly however many arrive at once.
func TestRequestResearchCapsAreAtomic(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	const n = 20
	for i := range n {
		addStory(t, st, "hn", fmt.Sprint(i), 0)
	}

	race := func(requests func(i int) (id string, requester int64), daily, perUser int) map[domain.ResearchOutcome]int {
		t.Helper()
		return raceRequests(t, st, n, domain.ResearchViaTelegram, requests, daily, perUser, 0)
	}
	rows := func() (requests, logged int) {
		t.Helper()
		_ = st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM research_requests), (SELECT count(*) FROM research_request_log)`).
			Scan(&requests, &logged)
		return
	}
	reset := func() {
		t.Helper()
		if _, err := st.pool.Exec(ctx, `TRUNCATE research_requests, research_request_log`); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("global cap", func(t *testing.T) {
		reset()
		got := race(func(i int) (string, int64) { return fmt.Sprint(i), int64(1000 + i) }, 5, 3)
		if got[domain.ResearchCreated] != 5 || got[domain.ResearchLimited] != n-5 {
			t.Errorf("outcomes %v, want 5 created and %d limited", got, n-5)
		}
		if r, l := rows(); r != 5 || l != 5 {
			t.Errorf("%d requests and %d log rows, want 5 and 5", r, l)
		}
	})
	t.Run("per-user cap", func(t *testing.T) {
		reset()
		got := race(func(i int) (string, int64) { return fmt.Sprint(i), 42 }, 100, 3)
		if got[domain.ResearchCreated] != 3 || got[domain.ResearchUserLimited] != n-3 {
			t.Errorf("outcomes %v, want 3 created and %d user-limited", got, n-3)
		}
		if r, l := rows(); r != 3 || l != 3 {
			t.Errorf("%d requests and %d log rows, want 3 and 3", r, l)
		}
	})
	t.Run("site cap", func(t *testing.T) {
		reset()
		got := raceRequests(t, st, n, domain.ResearchViaSite,
			func(i int) (string, int64) { return fmt.Sprint(i), 0 }, 100, 3, 2)
		if got[domain.ResearchCreated] != 2 || got[domain.ResearchLimited] != n-2 {
			t.Errorf("outcomes %v, want 2 created and %d limited", got, n-2)
		}
		if r, l := rows(); r != 2 || l != 2 {
			t.Errorf("%d requests and %d log rows, want 2 and 2", r, l)
		}
	})
	t.Run("one story", func(t *testing.T) {
		reset()
		got := race(func(i int) (string, int64) { return "7", int64(1000 + i) }, 100, 3)
		if got[domain.ResearchCreated] != 1 || got[domain.ResearchExisting] != n-1 {
			t.Errorf("outcomes %v, want 1 created and %d existing", got, n-1)
		}
		if r, l := rows(); r != 1 || l != 1 {
			t.Errorf("%d requests and %d log rows, want 1 and 1", r, l)
		}
	})
}

// raceRequests sends n requests at once, the i-th for the story and by the
// requester requests(i), and counts the outcomes.
func raceRequests(t *testing.T, st *Store, n int, via string, requests func(i int) (id string, requester int64),
	daily, perUser, site int) map[domain.ResearchOutcome]int {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := map[domain.ResearchOutcome]int{}
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, requester := requests(i)
			<-start
			_, o, err := st.RequestResearch(ctx, "hn", id, via, requester, daily, perUser, site)
			if err != nil {
				t.Errorf("RequestResearch: %v", err)
				return
			}
			mu.Lock()
			out[o]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	return out
}

// TestRequestResearchSiteCap: the site's anonymous requests have a cap of
// their own inside the global one, so they cannot spend the budget the
// channel's readers share; Telegram presses are not held by it.
func TestRequestResearchSiteCap(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	for i := 1; i <= 6; i++ {
		addStory(t, st, "hn", fmt.Sprint(i), int64(i))
	}
	request := func(id, via string, requester int64, want domain.ResearchOutcome) {
		t.Helper()
		// Global 5, 3 per user, 2 from the site.
		_, got, err := st.RequestResearch(ctx, "hn", id, via, requester, 5, 3, 2)
		if err != nil || got != want {
			t.Fatalf("RequestResearch %s via %s = %v err %v, want %v", id, via, got, err, want)
		}
	}
	request("1", domain.ResearchViaSite, 0, domain.ResearchCreated)
	request("2", domain.ResearchViaSite, 0, domain.ResearchCreated)
	request("3", domain.ResearchViaSite, 0, domain.ResearchLimited) // the site's 2 are spent
	if _, ok, _ := st.ResearchFor(ctx, "hn", "3"); ok {
		t.Error("a site-limited request was recorded")
	}
	// Telegram still has the rest of the global budget...
	request("3", domain.ResearchViaTelegram, 7, domain.ResearchCreated)
	request("4", domain.ResearchViaTelegram, 8, domain.ResearchCreated)
	request("5", domain.ResearchViaTelegram, 9, domain.ResearchCreated)
	// ...up to the global cap, which holds for everyone.
	request("6", domain.ResearchViaTelegram, 10, domain.ResearchLimited)
	// A site press for a story already requested only reports it.
	request("4", domain.ResearchViaSite, 0, domain.ResearchExisting)

	// The site's window rolls like the global one.
	if _, err := st.pool.Exec(ctx, `UPDATE research_request_log SET created_at = NOW() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	request("6", domain.ResearchViaSite, 0, domain.ResearchCreated)
}

func TestResearchQueue(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	for _, id := range []string{"a", "b", "c"} {
		addStory(t, st, "hn", id, 0)
	}

	if _, ok, err := st.ClaimResearch(ctx, time.Hour); err != nil || ok {
		t.Fatalf("claim of an empty queue: ok=%v err=%v", ok, err)
	}
	for _, id := range []string{"a", "b"} {
		if _, o, err := st.RequestResearch(ctx, "hn", id, domain.ResearchViaSite, 0, 10, 3, 0); err != nil || o != domain.ResearchCreated {
			t.Fatalf("request %s: %v %v", id, o, err)
		}
	}
	// a is older.
	if _, err := st.pool.Exec(ctx, `UPDATE research_requests SET requested_at = NOW() - interval '1 minute' WHERE external_id = 'a'`); err != nil {
		t.Fatal(err)
	}

	claimed := func(lease time.Duration, want string, attempts int) domain.ResearchRequest {
		t.Helper()
		r, ok, err := st.ClaimResearch(ctx, lease)
		if err != nil || !ok {
			t.Fatalf("claim (want %s): ok=%v err=%v", want, ok, err)
		}
		if r.ExternalID != want || r.Status != domain.ResearchRunning || r.Attempts != attempts {
			t.Fatalf("claimed %s/%s %s attempts %d, want %s running attempts %d", r.Source, r.ExternalID, r.Status, r.Attempts, want, attempts)
		}
		return r
	}
	noClaim := func(why string) {
		t.Helper()
		if r, ok, err := st.ClaimResearch(ctx, time.Hour); err != nil || ok {
			t.Fatalf("%s: claimed %+v ok=%v err=%v, want nothing", why, r, ok, err)
		}
	}
	leaseAhead := func(id string) float64 {
		t.Helper()
		var s float64
		if err := st.pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM lease_until - NOW()) FROM research_requests WHERE external_id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	claimed(35*time.Minute, "a", 1)
	if s := leaseAhead("a"); s < 34*60 || s > 35*60 {
		t.Errorf("lease runs %.0fs, want ~2100s on the database clock", s)
	}
	claimed(time.Hour, "b", 1)
	noClaim("both running under their leases")

	// A failed attempt with a retry waits out its backoff.
	longErr := "research: \x00bad\xffbyte " + strings.Repeat("я", 3000)
	if err := st.FailResearch(ctx, "hn", "a", longErr, true, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	r, _, _ := st.ResearchFor(ctx, "hn", "a")
	if r.Status != domain.ResearchQueued || r.Attempts != 1 || strings.ContainsRune(r.LastError, 0) ||
		!strings.HasPrefix(r.LastError, "research: bad�byte") || len([]rune(r.LastError)) > maxLastErrorRunes+1 {
		t.Errorf("after a retryable failure: status %s attempts %d error %d runes", r.Status, r.Attempts, len([]rune(r.LastError)))
	}
	noClaim("a is backing off")
	if _, err := st.pool.Exec(ctx, `UPDATE research_requests SET next_attempt_at = NOW() WHERE external_id = 'a'`); err != nil {
		t.Fatal(err)
	}
	claimed(time.Hour, "a", 2)

	// A final failure.
	if err := st.FailResearch(ctx, "hn", "a", "gave up", false, 0); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := st.ResearchFor(ctx, "hn", "a"); r.Status != domain.ResearchFailed || r.LastError != "gave up" {
		t.Errorf("after the final failure: %+v", r)
	}
	// Failing or releasing a request that is not running writes nothing.
	if err := st.FailResearch(ctx, "hn", "a", "late", true, 0); !errors.Is(err, store.ErrResearchNotRunning) {
		t.Errorf("fail of a failed request: %v, want ErrResearchNotRunning", err)
	}
	if err := st.ReleaseResearch(ctx, "hn", "a"); !errors.Is(err, store.ErrResearchNotRunning) {
		t.Errorf("release of a failed request: %v, want ErrResearchNotRunning", err)
	}
	if err := st.FailResearch(ctx, "hn", "zzz", "x", true, 0); !errors.Is(err, store.ErrResearchNotRunning) {
		t.Errorf("fail of no request: %v, want ErrResearchNotRunning", err)
	}
	noClaim("a failed for good, b running")

	// A release (shutdown) gives the attempt back and makes it due now.
	if err := st.ReleaseResearch(ctx, "hn", "b"); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := st.ResearchFor(ctx, "hn", "b"); r.Status != domain.ResearchQueued || r.Attempts != 0 {
		t.Errorf("after a release: %+v", r)
	}
	// A lease that ran out (the worker died) is claimed again, as an attempt.
	claimed(0, "b", 1)
	claimed(time.Hour, "b", 2)

	// Done: the digest is joined in.
	id := saveDigest(t, st, storyDigest("story-hn-b", "hn", "b"))
	if err := st.FinishResearch(ctx, "hn", "b", id); err != nil {
		t.Fatal(err)
	}
	r, _, _ = st.ResearchFor(ctx, "hn", "b")
	if r.Status != domain.ResearchDone || r.DigestID != id || r.DigestSlug != "story-hn-b" || r.LastError != "" {
		t.Errorf("after finishing: %+v", r)
	}
	var leaseNull bool
	_ = st.pool.QueryRow(ctx, `SELECT lease_until IS NULL FROM research_requests WHERE external_id = 'b'`).Scan(&leaseNull)
	if !leaseNull {
		t.Error("a finished request kept its lease")
	}
	if _, o, _ := st.RequestResearch(ctx, "hn", "b", domain.ResearchViaSite, 0, 10, 3, 0); o != domain.ResearchExisting {
		t.Errorf("request of a done story: %v, want Existing", o)
	}
	noClaim("everything done or failed")

	if err := st.FinishResearch(ctx, "hn", "zzz", id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("finish of no request: %v, want ErrNotFound", err)
	}
	if err := st.FinishResearch(ctx, "hn", "b", 0); err == nil {
		t.Error("finish with digest id 0 accepted")
	}
	if err := st.FinishResearch(ctx, "hn", "b", id+1000); err == nil {
		t.Error("finish with a missing digest accepted")
	}

	// Deleting the digest leaves the request, done without its digest.
	if _, err := st.pool.Exec(ctx, `DELETE FROM digests WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := st.ResearchFor(ctx, "hn", "b"); err != nil || !ok || r.Status != domain.ResearchDone || r.DigestID != 0 || r.DigestSlug != "" {
		t.Errorf("after the digest was deleted: %+v ok=%v err=%v", r, ok, err)
	}
	// A press then queues it again (an operator deleted a bad deep dive to
	// have it rewritten): it counts against the caps like a new request...
	if _, o, err := st.RequestResearch(ctx, "hn", "b", domain.ResearchViaSite, 0, 1, 3, 0); err != nil || o != domain.ResearchLimited {
		t.Errorf("re-queue of a deleted deep dive at the cap: %v err %v, want Limited", o, err)
	}
	r, o, err := st.RequestResearch(ctx, "hn", "b", domain.ResearchViaTelegram, 5, 10, 3, 0)
	if err != nil || o != domain.ResearchCreated || r.Status != domain.ResearchQueued || r.Attempts != 0 || r.DigestID != 0 {
		t.Errorf("re-queue of a deleted deep dive: %+v %v err %v, want Created and queued", r, o, err)
	}
	// ...and the worker takes it, and the story's slug is free again.
	claimed(time.Hour, "b", 1)
	id = saveDigest(t, st, storyDigest("story-hn-b", "hn", "b"))
	if err := st.FinishResearch(ctx, "hn", "b", id); err != nil {
		t.Fatal(err)
	}
	if _, o, _ := st.RequestResearch(ctx, "hn", "b", domain.ResearchViaSite, 0, 10, 3, 0); o != domain.ResearchExisting {
		t.Errorf("request of the rewritten deep dive: %v, want Existing", o)
	}
}

// TestClaimResearchIsAtomic: concurrent workers never take the same request.
func TestClaimResearchIsAtomic(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, testDB(t))
	const requests, workers = 6, 16
	for i := range requests {
		id := fmt.Sprint(i)
		addStory(t, st, "hn", id, 0)
		if _, o, err := st.RequestResearch(ctx, "hn", id, domain.ResearchViaSite, 0, 0, 0, 0); err != nil || o != domain.ResearchCreated {
			t.Fatalf("request %s: %v %v", id, o, err)
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]int{}
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, ok, err := st.ClaimResearch(ctx, time.Hour)
			if err != nil {
				t.Errorf("ClaimResearch: %v", err)
				return
			}
			if ok {
				mu.Lock()
				got[r.ExternalID]++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(got) != requests {
		t.Errorf("%d distinct requests claimed, want all %d", len(got), requests)
	}
	for id, n := range got {
		if n != 1 {
			t.Errorf("request %s claimed %d times", id, n)
		}
	}
}
