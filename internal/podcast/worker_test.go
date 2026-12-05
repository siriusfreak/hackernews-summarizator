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
	"hackernews-summarizator/internal/store/postgres"
	"hackernews-summarizator/internal/tts"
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

// workerFakeStore implements the queue, claim and fencing semantics of the
// Postgres store against the fake clock.
type workerFakeStore struct {
	mu         sync.Mutex
	clock      *workerClock
	digests    []domain.Digest
	rows       map[int64]workerSave
	saves      []workerSave
	claims     []workerSave // every successful claim, as claimed
	queries    int
	lastSince  time.Time
	lastGrace  time.Duration
	failSaves  int                           // the next n claims or saves fail
	afterQueue func(jobs []store.PodcastJob) // runs after each queue read, outside the lock
}

func newWorkerFakeStore(clock *workerClock, ds ...domain.Digest) *workerFakeStore {
	return &workerFakeStore{clock: clock, digests: ds, rows: map[int64]workerSave{}}
}

func (s *workerFakeStore) due(row workerSave) bool {
	return (row.p.Status == domain.PodcastPending || row.p.Status == domain.PodcastRendered) && !row.next.After(s.clock.Now())
}

func (s *workerFakeStore) PodcastQueue(ctx context.Context, since time.Time, grace time.Duration, limit int) ([]store.PodcastJob, error) {
	out := s.queue(since, grace, limit)
	if s.afterQueue != nil {
		s.afterQueue(out)
	}
	return out, nil
}

func (s *workerFakeStore) queue(since time.Time, grace time.Duration, limit int) []store.PodcastJob {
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
		if ok && !s.due(row) {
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
	return out
}

func (s *workerFakeStore) ClaimPodcast(ctx context.Context, id int64, lease time.Duration) (domain.Podcast, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Podcast{}, false, err // as pgx does
	}
	if s.failSaves > 0 {
		s.failSaves--
		return domain.Podcast{}, false, errors.New("database is down")
	}
	row, ok := s.rows[id]
	if ok && !s.due(row) {
		return domain.Podcast{}, false, nil
	}
	if !ok {
		row.p = domain.Podcast{DigestID: id, Status: domain.PodcastPending}
	}
	row.p.Claim++
	row.next = s.clock.Now().Add(lease)
	s.rows[id] = row
	s.claims = append(s.claims, row)
	return row.p, true, nil
}

func (s *workerFakeStore) SavePodcast(ctx context.Context, p domain.Podcast, retryIn time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err // as pgx does
	}
	if s.failSaves > 0 {
		s.failSaves--
		return errors.New("database is down")
	}
	row, ok := s.rows[p.DigestID]
	if !ok || row.p.Status == domain.PodcastPublished || (p.Claim != row.p.Claim && p.Status != domain.PodcastPublished) {
		return store.ErrNotClaimed
	}
	p.Claim = row.p.Claim
	sv := workerSave{p, s.clock.Now().Add(max(retryIn, 0))}
	s.rows[p.DigestID] = sv
	s.saves = append(s.saves, sv)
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
	mu     sync.Mutex
	sent   []telegram.Audio
	errs   []error // per call; beyond the list: success
	msgID  int64
	during func() // runs inside each upload, before it completes
}

func (p *workerFakePub) SendAudio(ctx context.Context, a telegram.Audio) (int64, error) {
	if p.during != nil {
		p.during()
	}
	if err := ctx.Err(); err != nil {
		return 0, err // the real client aborts the request
	}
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
	mu      sync.Mutex
	calls   []workerProduceCall
	errs    []error
	block   bool                            // wait for ctx instead
	during  func(ctx context.Context)       // runs inside each call, before it completes
	scripts []Script                        // what produceScript was asked to render
	blockFn func(ctx context.Context) error // with block: the error once ctx is done
}

var workerMP3 = []byte("ID3fake-mp3-bytes")

var workerScript = Script{Segments: []Segment{{Turns: []Turn{{Host: 0, Text: "Привет."}, {Host: 1, Text: "Привет!"}}}}, Names: [2]string{"Марина", "Олег"}}

func (f *workerFakeProduce) produce(ctx context.Context, d domain.Digest, tags audio.Tags, dst string) (Result, error) {
	f.mu.Lock()
	n := len(f.calls)
	f.calls = append(f.calls, workerProduceCall{d, tags, dst})
	var err error
	if n < len(f.errs) {
		err = f.errs[n]
	}
	f.mu.Unlock()
	if f.during != nil {
		f.during(ctx)
	}
	if f.block {
		<-ctx.Done()
		if f.blockFn != nil {
			return Result{Script: workerScript}, f.blockFn(ctx)
		}
		return Result{Script: workerScript}, fmt.Errorf("render: %w", ctx.Err())
	}
	if err != nil {
		return Result{Script: workerScript}, err
	}
	return f.encode(workerScript, dst)
}

// produceScript renders a given script: the worker's reuse path.
func (f *workerFakeProduce) produceScript(ctx context.Context, s Script, tags audio.Tags, dst string) (Result, error) {
	f.mu.Lock()
	f.scripts = append(f.scripts, s)
	f.mu.Unlock()
	return f.encode(s, dst)
}

func (f *workerFakeProduce) encode(s Script, dst string) (Result, error) {
	if err := os.WriteFile(dst, workerMP3, 0o644); err != nil {
		return Result{}, err
	}
	return Result{Script: s, Duration: 812*time.Second + 400*time.Millisecond, SizeBytes: int64(len(workerMP3))}, nil
}

func (f *workerFakeProduce) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

var workerShow = Show{Name: "Дайджест Хакер Ньюс", Hosts: [2]Host{{Name: "Марина", Voice: tts.ServerVoice("vivian")}, {Name: "Олег", Voice: tts.ServerVoice("aiden")}}}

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
	rig.w.produceScript = rig.produce.produceScript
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

	if got, want := rig.store.statuses(), []string{"rendered", "published"}; !slices.Equal(got, want) {
		t.Fatalf("saved statuses %v, want %v", got, want)
	}
	// The claim holds the job past its timeout so another replica skips it,
	// and the rendered row takes a fresh lease for the upload.
	lease := rig.clock.Now().Add(defaultJobTimeout + leaseSlack)
	if len(rig.store.claims) != 1 || rig.store.claims[0].p.Status != domain.PodcastPending || !rig.store.claims[0].next.Equal(lease) {
		t.Errorf("claims %+v", rig.store.claims)
	}
	if rendered := rig.store.saves[0]; !rendered.next.Equal(lease) {
		t.Errorf("rendered row due at %v, want %v: another replica could post it during the upload", rendered.next, lease)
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
	boom := errors.New("write script: the model answered nothing")
	rig.produce.errs = []error{boom, boom, boom, boom}

	for i, wait := range []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute} {
		rig.w.drain(context.Background())
		row := rig.store.row(d.ID)
		if row.p.Status != domain.PodcastPending || row.p.Attempts != i+1 || !row.next.Equal(rig.clock.Now().Add(wait)) ||
			row.p.LastError != "produce: write script: the model answered nothing" {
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
	if got, want := rig.store.statuses(), []string{"pending", "rendered", "published"}; !slices.Equal(got, want) {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if !strings.Contains(rig.store.saves[0].p.LastError, "vanished") || len(rig.store.claims) != 2 {
		t.Errorf("reason not recorded: %+v; claims %d", rig.store.saves[0].p, len(rig.store.claims))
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

// replica is a second worker on the rig's store, clock and volume: the other
// pod of a rolling update.
func (rig *workerRig) replica() (*Worker, *workerFakePub, *workerFakeProduce) {
	pub, prod := &workerFakePub{msgID: 9002}, &workerFakeProduce{}
	w := NewWorker(rig.w.cfg, rig.store, nil, nil, pub, renderLogger())
	w.now = rig.clock.Now
	w.produce, w.produceScript = prod.produce, prod.produceScript
	return w, pub, prod
}

func TestWorkerKeepsTheClaimThroughTheUpload(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	b, bPub, bProduce := rig.replica()
	// While A uploads (slowly), B drains the queue.
	rig.pub.during = func() {
		rig.clock.Advance(defaultJobTimeout)
		b.drain(context.Background())
	}
	rig.w.drain(context.Background())
	if rig.pub.calls() != 1 || bPub.calls() != 0 || bProduce.count() != 0 {
		t.Errorf("uploads A=%d B=%d, renders by B %d: the episode must go out once", rig.pub.calls(), bPub.calls(), bProduce.count())
	}
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPublished || row.TelegramMsgID != 9001 {
		t.Errorf("final row %+v", row)
	}
}

func TestWorkerSkipsAJobAnotherWorkerClaimed(t *testing.T) {
	older := workerDigest()
	older.ID, older.Slug, older.PublishedAt = 41, "2026-09-29", older.PublishedAt.Add(-10*time.Hour)
	rig := newWorkerRig(t, older, workerDigest())
	// Another replica claims the older job between A's queue read and A's claim.
	var once sync.Once
	rig.store.afterQueue = func(jobs []store.PodcastJob) {
		once.Do(func() {
			if _, ok, _ := rig.store.ClaimPodcast(context.Background(), jobs[0].Digest.ID, time.Hour); !ok {
				t.Error("the other replica could not claim")
			}
		})
	}
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || rig.produce.calls[0].d.ID != 42 {
		t.Fatalf("renders %+v, want only digest 42's", rig.produce.calls)
	}
	if row := rig.store.row(41).p; row.Status != domain.PodcastPending || row.Claim != 1 || len(rig.store.saves) != 2 {
		t.Errorf("the other replica's job was touched: %+v, saves %d", row, len(rig.store.saves))
	}
}

func TestWorkerDoesNotPostARenderAfterLosingItsClaim(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	// A's render outlives its lease (a frozen process); another replica
	// claims the job meanwhile.
	rig.produce.during = func(context.Context) {
		rig.clock.Advance(defaultJobTimeout + leaseSlack)
		if _, ok, _ := rig.store.ClaimPodcast(context.Background(), d.ID, defaultJobTimeout+leaseSlack); !ok {
			t.Error("the expired lease was not claimable")
		}
	}
	rig.w.drain(context.Background())
	if rig.pub.calls() != 0 {
		t.Error("a render whose claim was taken over was posted")
	}
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPending || row.Claim != 2 || len(rig.store.saves) != 0 {
		t.Errorf("the new owner's row was overwritten: %+v, saves %d", row, len(rig.store.saves))
	}
}

func TestWorkerKeepsARenderThatFinishedAtShutdown(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	rig.produce.during = func(context.Context) { cancel() } // SIGTERM as the encode finishes
	rig.w.drain(ctx)
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastRendered || row.p.FileName == "" || row.p.Attempts != 0 || !row.next.Equal(rig.clock.Now()) {
		t.Fatalf("after shutdown: %+v next %v; want the rendered row, released", row.p, row.next)
	}
	rig.w.drain(context.Background()) // the next pod
	if rig.produce.count() != 1 || rig.pub.calls() != 1 {
		t.Errorf("renders %d, uploads %d: the finished MP3 must be posted, not rendered again", rig.produce.count(), rig.pub.calls())
	}
}

func ttsDown() error {
	return fmt.Errorf("tts voices: %w: dial tcp 10.0.0.7:8000: connect: connection refused", tts.ErrUnavailable)
}

func TestWorkerWaitsOutATTSOutageWithoutSpendingAttempts(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	down, probes := true, 0
	rig.w.ttsReady = func(context.Context) error {
		probes++
		if down {
			return ttsDown()
		}
		return nil
	}
	// 90 minutes: counted like other failures, the budget ran out after ~70.
	for i := range 9 {
		rig.w.drain(context.Background())
		row := rig.store.row(d.ID)
		if row.p.Status != domain.PodcastPending || row.p.Attempts != 0 || !strings.HasPrefix(row.p.LastError, ttsOutagePrefix) ||
			!row.next.Equal(rig.clock.Now().Add(ttsRetryWait)) {
			t.Fatalf("after probe %d: %+v next %v", i+1, row.p, row.next)
		}
		rig.clock.Advance(ttsRetryWait)
	}
	if rig.produce.count() != 0 {
		t.Fatalf("a script was written %d times while the tts was down", rig.produce.count())
	}
	down = false
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || rig.pub.calls() != 1 || rig.store.row(d.ID).p.Status != domain.PodcastPublished || probes != 10 {
		t.Errorf("after the outage: renders %d, uploads %d, row %+v, probes %d", rig.produce.count(), rig.pub.calls(),
			rig.store.row(d.ID).p, probes)
	}
}

func TestWorkerRendersTheStoredScriptAfterAMidRenderOutage(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.produce.errs = []error{fmt.Errorf("render: chunk 3: %w: tts error 503", tts.ErrUnavailable)}
	rig.w.drain(context.Background())
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastPending || row.p.Attempts != 0 || row.p.Script != workerScript.String() ||
		!strings.HasPrefix(row.p.LastError, ttsOutagePrefix) || !row.next.Equal(rig.clock.Now().Add(ttsRetryWait)) {
		t.Fatalf("after the outage: %+v next %v", row.p, row.next)
	}
	rig.clock.Advance(ttsRetryWait)
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || len(rig.produce.scripts) != 1 || rig.produce.scripts[0].String() != workerScript.String() {
		t.Fatalf("writer calls %d, stored-script renders %d: the retry must render the script already paid for",
			rig.produce.count(), len(rig.produce.scripts))
	}
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPublished || row.LastError != "" {
		t.Errorf("final %+v", row)
	}
}

func TestWorkerReusesOnlyScriptsTheServicesCutShort(t *testing.T) {
	const old = "Марина: Старый сценарий."
	cases := []struct {
		name      string
		lastError string
		script    string
		ttsDown   bool // the health check fails once first
		reused    bool
	}{
		{"failed otherwise", "produce: render: dropped 7% of the text", old, false, false},
		{"tts down after a failure otherwise", "produce: render: dropped 7% of the text", old, true, false},
		{"the script could not be said", "script: render: 5 of 66 chunks lost text (limit 3): too many chunks dropped", old, false, false},
		{"the writer failed", "write: write script: the model answered nothing", old, false, false},
		{"stored script does not parse", ttsOutagePrefix + "tts error 503", "Кто-то: реплика", false, false},
		{"the render ran out of time", "render: chunk 3/66: context deadline exceeded", old, false, true},
		{"the encode failed", "encode: encode mp3: ffmpeg: exit status 1", old, false, true},
		{"the encode failed, then the tts went down", "encode: encode mp3: ffmpeg: exit status 1", old, true, true},
		{"the file vanished", fileVanishedPrefix + `"hn-digest-2026-09-29-2.mp3" was gone`, old, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := workerDigest()
			rig := newWorkerRig(t, d)
			rig.store.rows[d.ID] = workerSave{domain.Podcast{DigestID: d.ID, Status: domain.PodcastPending, Attempts: 1,
				LastError: tc.lastError, Script: tc.script}, rig.clock.Now()}
			if tc.ttsDown {
				rig.w.ttsReady = func(context.Context) error { return ttsDown() }
				rig.w.drain(context.Background())
				if row := rig.store.row(d.ID).p; (row.Script != "") != tc.reused || row.Attempts != 1 {
					t.Fatalf("while waiting for the tts: %+v; only a reusable script may be kept", row)
				}
				rig.w.ttsReady = nil
				rig.clock.Advance(ttsRetryWait)
			}
			rig.w.drain(context.Background())
			switch {
			case tc.reused && (rig.produce.count() != 0 || len(rig.produce.scripts) != 1 || rig.produce.scripts[0].String() != old):
				t.Errorf("writer calls %d, stored-script renders %d; want the stored script rendered again",
					rig.produce.count(), len(rig.produce.scripts))
			case !tc.reused && (rig.produce.count() != 1 || len(rig.produce.scripts) != 0):
				t.Errorf("writer calls %d, stored-script renders %d; want a new script", rig.produce.count(), len(rig.produce.scripts))
			}
			if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPublished {
				t.Errorf("final %+v", row)
			}
		})
	}
}

// TestWorkerLabelsFailuresWithTheirStage: last_error names the stage
// Result.Stage reports, once, so the next attempt can tell whether the
// script is worth rendering again.
func TestWorkerLabelsFailuresWithTheirStage(t *testing.T) {
	cases := []struct {
		stage, err, want string
	}{
		{StageRender, "render: chunk 3/66: tts error 400: bad voice", "render: chunk 3/66: tts error 400: bad voice"},
		{StageScript, "render: 5 of 66 chunks lost text", "script: render: 5 of 66 chunks lost text"},
		{StageEncode, "encode mp3: ffmpeg: exit status 1", "encode: encode mp3: ffmpeg: exit status 1"},
		{"", "write script: the model answered nothing", "produce: write script: the model answered nothing"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			d := workerDigest()
			rig := newWorkerRig(t, d)
			rig.w.produce = func(context.Context, domain.Digest, audio.Tags, string) (Result, error) {
				return Result{Script: workerScript, Stage: tc.stage}, errors.New(tc.err)
			}
			rig.w.drain(context.Background())
			row := rig.store.row(d.ID).p
			if row.LastError != tc.want || row.Attempts != 1 || row.Script != workerScript.String() {
				t.Errorf("row %+v, want last_error %q", row, tc.want)
			}
		})
	}
}

// TestWorkerDropsAnOlderScriptWhenTheAttemptWroteNone: a render whose own
// preflight met the TTS down wrote no script; the one stored from an earlier
// attempt (here one the TTS could not say) must not be kept as if the outage
// had cut it short.
func TestWorkerDropsAnOlderScriptWhenTheAttemptWroteNone(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.store.rows[d.ID] = workerSave{domain.Podcast{DigestID: d.ID, Status: domain.PodcastPending, Attempts: 1,
		LastError: "script: render: 5 of 66 chunks lost text", Script: "Марина: Старый сценарий."}, rig.clock.Now()}
	rig.w.produce = func(context.Context, domain.Digest, audio.Tags, string) (Result, error) {
		return Result{Stage: StagePreflight}, fmt.Errorf("tts preflight: %w", ttsDown())
	}
	rig.w.drain(context.Background())
	if row := rig.store.row(d.ID).p; row.Script != "" || !strings.HasPrefix(row.LastError, ttsOutagePrefix) || row.Attempts != 1 {
		t.Errorf("after the outage: %+v; the older script must not pass for a reusable one", row)
	}
}

func TestWorkerJobTimeoutCountsEvenAsATTSOutage(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.produce.block = true
	rig.produce.blockFn = func(ctx context.Context) error {
		return fmt.Errorf("render: %w: %w", tts.ErrUnavailable, ctx.Err())
	}
	rig.w.cfg.JobTimeout = 20 * time.Millisecond
	rig.w.drain(context.Background())
	if row := rig.store.row(d.ID).p; row.Attempts != 1 || !strings.HasPrefix(row.LastError, "produce: ") {
		t.Errorf("after a timeout: %+v", row)
	}
}

func TestWorkerGivesUpOnTheTTSAtTheLookback(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.w.ttsReady = func(context.Context) error { return ttsDown() }
	rig.clock.t = d.PublishedAt.Add(defaultLookback - ttsRetryWait - time.Minute)
	rig.w.drain(context.Background())
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPending {
		t.Fatalf("with a try left inside the lookback: %+v", row)
	}
	rig.clock.Advance(ttsRetryWait) // the next try would fall outside it
	rig.w.drain(context.Background())
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastFailed || row.Attempts != 0 || !strings.HasPrefix(row.LastError, ttsOutagePrefix) {
		t.Errorf("at the end of the lookback: %+v", row)
	}
}

// TestWorkerProbesTheTTSWithThePreflight: the worker's health check is the
// renderer's Preflight, so an outage is told apart from an endpoint quirk the
// same way Produce tells it.
func TestWorkerProbesTheTTSWithThePreflight(t *testing.T) {
	cases := []struct {
		name string
		sp   Speaker
		down bool // the probe reports tts.ErrUnavailable
	}{
		{"up", &voicedTTS{voices: []string{"vivian", "aiden"}}, false},
		{"down", &voicedTTS{err: ttsDown()}, true},
		{"an endpoint quirk", &voicedTTS{err: errors.New("tts voices: tts error 404: not found")}, false},
		{"no voices list", newRenderFakeTTS(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRenderer(tc.sp, workerShow, renderLogger())
			w := NewWorker(WorkerConfig{Show: workerShow}, nil, nil, r, nil, renderLogger())
			err := w.ttsReady(context.Background())
			if errors.Is(err, tts.ErrUnavailable) != tc.down || (!tc.down && err != nil) {
				t.Errorf("probe = %v, want down=%v", err, tc.down)
			}
		})
	}
	if w := NewWorker(WorkerConfig{Show: workerShow}, nil, nil, nil, nil, renderLogger()); w.ttsReady != nil {
		t.Error("a worker without a renderer has a probe")
	}
}

func TestWorkerRendersWhenTheHealthCheckItselfFails(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	rig.w.ttsReady = func(context.Context) error { return errors.New("tts voices: tts error 404: not found") }
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || rig.pub.calls() != 1 {
		t.Errorf("renders %d, uploads %d: a broken check must not block rendering", rig.produce.count(), rig.pub.calls())
	}
}

func TestWorkerShutdownDuringTheHealthCheck(t *testing.T) {
	d := workerDigest()
	rig := newWorkerRig(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	rig.w.ttsReady = func(ctx context.Context) error {
		cancel()
		return fmt.Errorf("tts voices: %w", ctx.Err())
	}
	rig.w.drain(ctx)
	row := rig.store.row(d.ID)
	if row.p.Status != domain.PodcastPending || row.p.Attempts != 0 || row.p.LastError != "" || !row.next.Equal(rig.clock.Now()) {
		t.Errorf("after shutdown: %+v next %v; the job must be released untouched", row.p, row.next)
	}
}

// workerPG opens a throwaway database on the server PODCAST_PG_URL points at
// (see internal/store/postgres), migrated by the real store, holding one
// announced digest.
//
//	docker run -d --rm --name podcast-pg-test -e POSTGRES_PASSWORD=postgres -p 55433:5432 postgres:16-alpine
//	PODCAST_PG_URL=postgres://postgres:postgres@localhost:55433/postgres?sslmode=disable go test -run PG ./internal/podcast/
func workerPG(t *testing.T) *postgres.Store {
	t.Helper()
	base := os.Getenv("PODCAST_PG_URL")
	if base == "" {
		t.Skip("PODCAST_PG_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	st, err := postgres.NewStore(ctx, e2eDatabase(t, base))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	id, err := st.SaveDigest(ctx, domain.Digest{Slug: "2026-09-30", Title: "T", Article: "a",
		URL: "https://digest.example/digests/2026-09-30", PeriodStart: time.Now().Add(-time.Hour), PeriodEnd: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetDigestAnnouncement(ctx, id, 77); err != nil {
		t.Fatal(err)
	}
	return st
}

// workerOnPG is one replica on the real store and clock, sharing the volume
// and the render counter with the others.
func workerOnPG(st *postgres.Store, dir string, prod *workerFakeProduce, pub Publisher) *Worker {
	w := NewWorker(WorkerConfig{Dir: dir, SiteBaseURL: "https://digest.example", Show: workerShow}, st, nil, nil, pub, renderLogger())
	w.produce, w.produceScript = prod.produce, prod.produceScript
	return w
}

// TestWorkerReplicasOnPG runs overlapping replicas against Postgres: however
// their queue reads and uploads interleave, the episode is rendered once and
// posted once.
func TestWorkerReplicasOnPG(t *testing.T) {
	ctx := context.Background()
	since := func() time.Time { return time.Now().Add(-defaultLookback) }

	for _, tc := range []struct {
		name     string
		rendered bool // a previous pod rendered the episode and released it
	}{{"no row yet", false}, {"rendered and due", true}} {
		t.Run("all read the queue before any claims/"+tc.name, func(t *testing.T) {
			st := workerPG(t)
			dir, prod := t.TempDir(), &workerFakeProduce{}
			wantRenders := 1
			if tc.rendered {
				wantRenders = 0
				jobs, err := st.PodcastQueue(ctx, since(), defaultAnnounceGrace, 1)
				if err != nil || len(jobs) != 1 {
					t.Fatalf("queue: %d jobs, %v", len(jobs), err)
				}
				p, _, err := st.ClaimPodcast(ctx, jobs[0].Digest.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				p.Status, p.FileName, p.DurationSec = domain.PodcastRendered, FileName(jobs[0].Digest), 60
				if err := os.WriteFile(filepath.Join(dir, p.FileName), workerMP3, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := st.SavePodcast(ctx, p, 0); err != nil {
					t.Fatal(err)
				}
			}
			const replicas = 4
			pubs := make([]*workerFakePub, replicas)
			var read, done sync.WaitGroup
			read.Add(replicas)
			for i := range replicas {
				pubs[i] = &workerFakePub{msgID: int64(100 + i)}
				w := workerOnPG(st, dir, prod, pubs[i])
				done.Add(1)
				go func() {
					defer done.Done()
					jobs, err := st.PodcastQueue(ctx, since(), defaultAnnounceGrace, 1)
					read.Done()
					read.Wait() // every replica holds the same snapshot
					if err != nil || len(jobs) != 1 {
						t.Errorf("queue: %d jobs, %v", len(jobs), err)
						return
					}
					w.process(ctx, jobs[0])
				}()
			}
			done.Wait()
			uploads := 0
			for _, p := range pubs {
				uploads += p.calls()
			}
			if prod.count() != wantRenders || uploads != 1 {
				t.Errorf("renders %d, uploads %d; want %d and 1", prod.count(), uploads, wantRenders)
			}
		})
	}

	t.Run("another replica drains during the upload", func(t *testing.T) {
		st := workerPG(t)
		dir, prod := t.TempDir(), &workerFakeProduce{}
		entered, release := make(chan struct{}), make(chan struct{})
		aPub := &workerFakePub{msgID: 1, during: func() {
			close(entered)
			<-release
		}}
		bPub := &workerFakePub{msgID: 2}
		a, b := workerOnPG(st, dir, prod, aPub), workerOnPG(st, dir, prod, bPub)

		done := make(chan struct{})
		go func() {
			defer close(done)
			a.drain(ctx)
		}()
		<-entered // A is inside SendAudio
		if jobs, err := st.PodcastQueue(ctx, since(), defaultAnnounceGrace, 0); err != nil || len(jobs) != 0 {
			t.Errorf("queue during the upload: %d jobs, %v; want none", len(jobs), err)
		}
		b.drain(ctx)
		close(release)
		<-done
		b.drain(ctx)
		if prod.count() != 1 || aPub.calls()+bPub.calls() != 1 {
			t.Errorf("renders %d, uploads A=%d B=%d; want one of each", prod.count(), aPub.calls(), bPub.calls())
		}
	})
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
