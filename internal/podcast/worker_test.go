package podcast

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store"
)

type workerClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *workerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *workerClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type workerSave struct {
	p    domain.Podcast
	next time.Time
}

// workerFakeStore implements the queue semantics of the Postgres store
// against the fake clock.
type workerFakeStore struct {
	mu        sync.Mutex
	clock     *workerClock
	digests   []domain.Digest
	rows      map[int64]workerSave
	saves     []workerSave
	queries   int
	lastSince time.Time
	lastGrace time.Duration
	failSaves int // the next n saves fail
}

func newWorkerFakeStore(clock *workerClock, ds ...domain.Digest) *workerFakeStore {
	return &workerFakeStore{clock: clock, digests: ds, rows: map[int64]workerSave{}}
}

func (s *workerFakeStore) PodcastQueue(ctx context.Context, since time.Time, grace time.Duration, limit int) ([]store.PodcastJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries++
	s.lastSince, s.lastGrace = since, grace
	now := s.clock.Now()
	ds := slices.Clone(s.digests)
	slices.SortFunc(ds, func(a, b domain.Digest) int { return a.PublishedAt.Compare(b.PublishedAt) })
	var out []store.PodcastJob
	for _, d := range ds {
		if d.Slug == "" || d.PublishedAt.Before(since) {
			continue
		}
		if d.AnnounceMessageID == 0 && !d.PublishedAt.Before(now.Add(-grace)) {
			continue
		}
		row, ok := s.rows[d.ID]
		if ok && !((row.p.Status == domain.PodcastPending || row.p.Status == domain.PodcastRendered) && !row.next.After(now)) {
			continue
		}
		job := store.PodcastJob{Digest: d, Exists: ok, Podcast: domain.Podcast{DigestID: d.ID, Status: domain.PodcastPending}}
		if ok {
			job.Podcast = row.p
		}
		out = append(out, job)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (s *workerFakeStore) SavePodcast(ctx context.Context, p domain.Podcast, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSaves > 0 {
		s.failSaves--
		return errors.New("database is down")
	}
	if next.IsZero() {
		next = s.clock.Now()
	}
	s.rows[p.DigestID] = workerSave{p, next}
	s.saves = append(s.saves, workerSave{p, next})
	return nil
}

func (s *workerFakeStore) row(id int64) workerSave {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[id]
}

func (s *workerFakeStore) statuses() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, sv := range s.saves {
		out = append(out, sv.p.Status)
	}
	return out
}

type workerFakePub struct {
	mu    sync.Mutex
	sent  []telegram.Audio
	errs  []error // per call; beyond the list: success
	msgID int64
}

func (p *workerFakePub) SendAudio(ctx context.Context, a telegram.Audio) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.sent)
	p.sent = append(p.sent, a)
	if n < len(p.errs) && p.errs[n] != nil {
		return 0, p.errs[n]
	}
	return p.msgID, nil
}

func (p *workerFakePub) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

type workerProduceCall struct {
	d    domain.Digest
	tags audio.Tags
	dst  string
}

// workerFakeProduce writes a fake MP3 to dst unless errs says otherwise.
type workerFakeProduce struct {
	mu    sync.Mutex
	calls []workerProduceCall
	errs  []error
	block bool // wait for ctx instead
}

var workerMP3 = []byte("ID3fake-mp3-bytes")

func (f *workerFakeProduce) produce(ctx context.Context, d domain.Digest, tags audio.Tags, dst string) (Result, error) {
	f.mu.Lock()
	n := len(f.calls)
	f.calls = append(f.calls, workerProduceCall{d, tags, dst})
	var err error
	if n < len(f.errs) {
		err = f.errs[n]
	}
	f.mu.Unlock()
	script := Script{Segments: []Segment{{Turns: []Turn{{Host: 0, Text: "Привет."}, {Host: 1, Text: "Привет!"}}}}, Names: [2]string{"Марина", "Олег"}}
	if f.block {
		<-ctx.Done()
		return Result{Script: script}, fmt.Errorf("render: %w", ctx.Err())
	}
	if err != nil {
		return Result{Script: script}, err
	}
	if err := os.WriteFile(dst, workerMP3, 0o644); err != nil {
		return Result{}, err
	}
	return Result{Script: script, Duration: 812*time.Second + 400*time.Millisecond, SizeBytes: int64(len(workerMP3))}, nil
}

func (f *workerFakeProduce) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

var workerShow = Show{Name: "Дайджест Хакер Ньюс", Hosts: [2]Host{{Name: "Марина", Voice: "vivian"}, {Name: "Олег", Voice: "aiden"}}}

type workerRig struct {
	clock   *workerClock
	store   *workerFakeStore
	pub     *workerFakePub
	produce *workerFakeProduce
	w       *Worker
	dir     string
}

func newWorkerRig(t *testing.T, ds ...domain.Digest) *workerRig {
	t.Helper()
	clock := &workerClock{t: time.Date(2026, 9, 29, 18, 20, 0, 0, time.UTC)}
	rig := &workerRig{
		clock:   clock,
		store:   newWorkerFakeStore(clock, ds...),
		pub:     &workerFakePub{msgID: 9001},
		produce: &workerFakeProduce{},
		dir:     t.TempDir(),
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	rig.w = NewWorker(WorkerConfig{
		Dir:         rig.dir,
		SiteBaseURL: "https://digest.example/",
		Show:        workerShow,
		Location:    berlin,
	}, rig.store, nil, nil, rig.pub, renderLogger())
	rig.w.now = clock.Now
	rig.w.produce = rig.produce.produce
	return rig
}

func workerDigest() domain.Digest {
	return domain.Digest{
		ID:                42,
		Slug:              "2026-09-29-2",
		Title:             "DevDay & <агенты>: \"чужие\" границы",
		URL:               "https://digest.example/digests/2026-09-29-2",
		PublishedAt:       time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
		PeriodEnd:         time.Date(2026, 9, 29, 18, 0, 0, 0, time.UTC),
		AnnounceMessageID: 777,
	}
}

func TestWorkerRendersAndPublishes(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.w.drain(context.Background())

	if got, want := rig.store.statuses(), []string{"pending", "rendered", "published"}; !slices.Equal(got, want) {
		t.Fatalf("saved statuses %v, want %v", got, want)
	}
	// The claim holds the job past its timeout so another replica skips it.
	if claim := rig.store.saves[0]; !claim.next.Equal(rig.clock.Now().Add(defaultJobTimeout + leaseSlack)) {
		t.Errorf("claim next_attempt_at %v", claim.next)
	}

	row := rig.store.row(d.ID).p
	name := "hn-digest-2026-09-29-2.mp3"
	if row.Status != domain.PodcastPublished || row.TelegramMsgID != 9001 || row.FileName != name ||
		row.DurationSec != 812 || row.SizeBytes != int64(len(workerMP3)) || row.Attempts != 0 || row.LastError != "" ||
		row.Script != "Марина: Привет.\nОлег: Привет!" {
		t.Errorf("final row %+v", row)
	}

	if rig.produce.count() != 1 {
		t.Fatalf("produce called %d times", rig.produce.count())
	}
	call := rig.produce.calls[0]
	if call.dst != filepath.Join(rig.dir, name) {
		t.Errorf("dst %s", call.dst)
	}
	tags := call.tags
	if tags.Title != d.Title || tags.Artist != workerShow.Name || tags.Album != workerShow.Name ||
		tags.Date != "2026-09-29" || tags.Comment != d.URL || !bytes.Equal(tags.Cover, Cover()) {
		t.Errorf("tags %+v", tags)
	}

	if rig.pub.calls() != 1 {
		t.Fatalf("SendAudio called %d times", rig.pub.calls())
	}
	a := rig.pub.sent[0]
	wantCaption := "<b>Подкаст: DevDay &amp; &lt;агенты&gt;: &quot;чужие&quot; границы</b>\n" +
		"Марина и Олег обсуждают выпуск, 14 мин.\n\n" +
		"<a href=\"https://digest.example/digests/2026-09-29-2\">Текст выпуска →</a>"
	if a.Caption != wantCaption {
		t.Errorf("caption\n%q\nwant\n%q", a.Caption, wantCaption)
	}
	if a.FileName != name || !bytes.Equal(a.Data, workerMP3) || a.Title != d.Title || a.Performer != workerShow.Name ||
		a.DurationSec != 812 || a.ReplyTo != 777 || !bytes.Equal(a.Thumbnail, Cover()) {
		t.Errorf("audio %+v", a)
	}
	if !rig.store.lastSince.Equal(rig.clock.Now().Add(-defaultLookback)) || rig.store.lastGrace != defaultAnnounceGrace {
		t.Errorf("queue asked with since %v grace %v", rig.store.lastSince, rig.store.lastGrace)
	}
}

func TestWorkerPostsStandaloneWithoutAnnouncement(t *testing.T) {
	d := workerDigest()
	d.AnnounceMessageID = 0
	d.URL = ""
	rig := newWorkerRig(t, d)

	rig.w.drain(context.Background()) // inside the grace period: not yet
	if rig.produce.count() != 0 {
		t.Fatal("rendered before the announcement grace ran out")
	}
	rig.clock.Advance(defaultAnnounceGrace)
	rig.w.drain(context.Background())
	if rig.pub.calls() != 1 {
		t.Fatalf("SendAudio called %d times", rig.pub.calls())
	}
	a := rig.pub.sent[0]
	if a.ReplyTo != 0 || !strings.Contains(a.Caption, `href="https://digest.example/digests/2026-09-29-2"`) {
		t.Errorf("reply %d, caption %q", a.ReplyTo, a.Caption)
	}
	if got := rig.produce.calls[0].tags.Comment; got != "https://digest.example/digests/2026-09-29-2" {
		t.Errorf("comment tag %q", got)
	}
}

func TestWorkerRenderFailuresBackOffThenFail(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	boom := errors.New("render: tts unavailable")
	rig.produce.errs = []error{boom, boom, boom, boom}

	for i, wait := range []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute} {
		rig.w.drain(context.Background())
		row := rig.store.row(d.ID)
		if row.p.Status != domain.PodcastPending || row.p.Attempts != i+1 || !row.next.Equal(rig.clock.Now().Add(wait)) ||
			row.p.LastError != "produce: render: tts unavailable" {
			t.Fatalf("after failure %d: %+v next %v", i+1, row.p, row.next)
		}
		if row.p.Script == "" {
			t.Error("the failed script was not kept for inspection")
		}
		rig.clock.Advance(wait - time.Second)
		rig.w.drain(context.Background())
		if rig.produce.count() != i+1 {
			t.Fatalf("retried before the backoff ran out")
		}
		rig.clock.Advance(time.Second)
	}
	rig.w.drain(context.Background())
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastFailed || row.p.Attempts != 4 {
		t.Fatalf("after the last failure: %+v", row.p)
	}
	rig.clock.Advance(24 * time.Hour)
	rig.w.drain(context.Background())
	if rig.produce.count() != 4 || rig.pub.calls() != 0 {
		t.Errorf("produce %d, publish %d after giving up", rig.produce.count(), rig.pub.calls())
	}
}

func TestWorkerPublishFailureRetriesOnlyTheUpload(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.pub.errs = []error{errors.New("telegram error 502: Bad Gateway")}

	rig.w.drain(context.Background())
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastRendered || row.p.Attempts != 1 || !row.next.Equal(rig.clock.Now().Add(5*time.Minute)) ||
		!strings.HasPrefix(row.p.LastError, "publish: ") || row.p.FileName == "" {
		t.Fatalf("after the failed upload: %+v", row.p)
	}
	rig.clock.Advance(5 * time.Minute)
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || rig.pub.calls() != 2 {
		t.Errorf("produce %d, publish %d: the retry must upload, not render", rig.produce.count(), rig.pub.calls())
	}
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPublished || row.LastError != "" {
		t.Errorf("final %+v", row)
	}
}

func TestWorkerPublishGivesUpAndKeepsTheFile(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	e := errors.New("telegram error 400: chat not found")
	rig.pub.errs = []error{e, e, e, e}
	for range 4 {
		rig.w.drain(context.Background())
		rig.clock.Advance(time.Hour)
	}
	row := rig.store.row(d.ID).p
	if row.Status != domain.PodcastFailed || row.Attempts != 4 || rig.pub.calls() != 4 {
		t.Fatalf("row %+v, uploads %d", row, rig.pub.calls())
	}
	if _, err := os.Stat(filepath.Join(rig.dir, row.FileName)); err != nil {
		t.Errorf("the rendered file should stay playable on the site: %v", err)
	}
}

func TestWorkerRerendersWhenTheFileVanished(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.store.rows[d.ID] = workerSave{domain.Podcast{
		DigestID: d.ID, Status: domain.PodcastRendered, FileName: "hn-digest-2026-09-29-2.mp3", DurationSec: 700, SizeBytes: 5,
	}, rig.clock.Now()}

	rig.w.drain(context.Background())
	if got, want := rig.store.statuses(), []string{"rendered", "pending", "pending", "rendered", "published"}; !slices.Equal(got, want) {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if !strings.Contains(rig.store.saves[1].p.LastError, "vanished") {
		t.Errorf("reason not recorded: %+v", rig.store.saves[1].p)
	}
	if rig.produce.count() != 1 || rig.pub.calls() != 1 {
		t.Errorf("produce %d, publish %d", rig.produce.count(), rig.pub.calls())
	}
}

func TestWorkerShutdownDoesNotCountAnAttempt(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.produce.block = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		rig.w.drain(ctx)
		close(done)
	}()
	for rig.produce.count() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastPending || row.p.Attempts != 0 || row.p.LastError != "" || !row.next.Equal(rig.clock.Now()) {
		t.Errorf("after shutdown: %+v next %v; the job must be released untouched", row.p, row.next)
	}
}

func TestWorkerJobTimeoutCountsAsAFailure(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.produce.block = true
	rig.w.cfg.JobTimeout = 20 * time.Millisecond
	rig.w.drain(context.Background())
	row := rig.store.row(d.ID)
	if row.p.Attempts != 1 || !strings.Contains(row.p.LastError, "deadline exceeded") {
		t.Errorf("after a timeout: %+v", row.p)
	}
}

func TestWorkerStopsWhenStateCannotBeSaved(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.store.failSaves = 100
	rig.w.drain(context.Background())
	if rig.store.queries != 1 || rig.produce.count() != 0 {
		t.Errorf("queries %d, produce %d: the worker must not spin on a job it cannot claim", rig.store.queries, rig.produce.count())
	}
}

func TestWorkerProcessesOldestFirst(t *testing.T) {
	older := workerDigest()
	older.ID, older.Slug, older.PublishedAt = 41, "2026-09-29", older.PublishedAt.Add(-10*time.Hour)
	newer := workerDigest()
	rig := newWorkerRig(t, newer, older)
	rig.w.drain(context.Background())
	if rig.produce.count() != 2 || rig.produce.calls[0].d.ID != 41 || rig.produce.calls[1].d.ID != 42 {
		t.Errorf("order: %+v", rig.produce.calls)
	}
}

func TestWorkerNotifyWakesRun(t *testing.T) {
	rig := newWorkerRig(t)
	for range 100 {
		rig.w.Notify() // never blocks, coalesces
	}
	rig.w.cfg.PollInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		rig.w.Run(ctx)
		close(done)
	}()
	// Let the start-up drain and the pending wake-up run on an empty queue.
	deadline := time.Now().Add(2 * time.Second)
	for rig.store.queriesSoFar() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	rig.store.mu.Lock()
	rig.store.digests = append(rig.store.digests, workerDigest())
	rig.store.mu.Unlock()
	rig.w.Notify()
	for rig.pub.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rig.pub.calls() != 1 {
		t.Fatal("Notify did not wake the worker")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
}

func (s *workerFakeStore) queriesSoFar() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queries
}

func TestWorkerRemovesOnlyStaleTempFiles(t *testing.T) {
	rig := newWorkerRig(t)
	rig.clock.t = time.Now()
	stale := filepath.Join(rig.dir, ".hn-digest-a.mp3.123.tmp")
	fresh := filepath.Join(rig.dir, ".hn-digest-b.mp3.456.tmp")
	episode := filepath.Join(rig.dir, "hn-digest-c.mp3")
	for _, f := range []string{stale, fresh, episode} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(episode, old, old); err != nil {
		t.Fatal(err)
	}
	rig.w.removeStaleTemp()
	for f, want := range map[string]bool{stale: false, fresh: true, episode: true} {
		if _, err := os.Stat(f); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", filepath.Base(f), err == nil, want)
		}
	}
}

func TestFileName(t *testing.T) {
	cases := map[string]string{
		"2026-09-29-2": "hn-digest-2026-09-29-2.mp3",
		"Story_ABC.x":  "hn-digest-story-abc-x.mp3",
		"":             "hn-digest-42.mp3",
	}
	for slug, want := range cases {
		got := FileName(domain.Digest{ID: 42, Slug: slug})
		if got != want {
			t.Errorf("FileName(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestEpisodeCaption(t *testing.T) {
	cases := []struct {
		dur  time.Duration
		want string
	}{
		{812 * time.Second, "14 мин."},
		{779 * time.Second, "13 мин."},
		{20 * time.Second, "1 мин."},
	}
	for _, tc := range cases {
		if got := EpisodeCaption("T", "https://x/y?a=1&b=2", workerShow, tc.dur); !strings.Contains(got, tc.want) ||
			!strings.Contains(got, `href="https://x/y?a=1&amp;b=2"`) {
			t.Errorf("caption %q, want %q and an escaped href", got, tc.want)
		}
	}
	long := EpisodeCaption(strings.Repeat("я", 2000), "https://x", workerShow, time.Minute)
	if n := len([]rune(long)); n > 1024 {
		t.Errorf("caption is %d runes", n)
	}
}
