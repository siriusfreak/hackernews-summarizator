package podcast

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/podcast/voices"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store/postgres"
	"hackernews-summarizator/internal/stt"
	"hackernews-summarizator/internal/tts"
	"hackernews-summarizator/internal/web"
)

// TestE2EWorker runs the whole podcast path against real services except
// Telegram: a throwaway Postgres database (migrated by the real store), the
// real TTS and whisper, ffmpeg, a fake Bot API behind telegram.WithAPIBase,
// and the site's /podcasts route. Opt-in:
//
//	docker run -d --rm --name podcast-e2e-pg -e POSTGRES_PASSWORD=postgres -p 55434:5432 postgres:16-alpine
//	PODCAST_E2E=1 PODCAST_E2E_PG_URL=postgres://postgres:postgres@localhost:55434/postgres?sslmode=disable \
//	  [TTS_PROFILE=ru TTS_BASE_URL=https://tts-ru.i.siriusfrk.me/v1] WHISPER_BASE_URL=https://whisper.i.siriusfrk.me/v1 \
//	  [PODCAST_E2E_SCRIPT=script.txt | NEBIUS_API_KEY=…] [PODCAST_E2E_OUT=dir] \
//	  go test -run TestE2EWorker -timeout 30m -v ./internal/podcast/
//
// With PODCAST_E2E_SCRIPT the LLM is skipped and that script is rendered;
// otherwise the real writer and judge write one. TTS_PROFILE=de renders with
// the German-tuned model (https://tts.i.siriusfrk.me/v1, vivian and aiden).
func TestE2EWorker(t *testing.T) {
	if os.Getenv("PODCAST_E2E") != "1" {
		t.Skip("set PODCAST_E2E=1 (and PODCAST_E2E_PG_URL) to run the end-to-end worker test")
	}
	pgURL := os.Getenv("PODCAST_E2E_PG_URL")
	if pgURL == "" {
		t.Fatal("PODCAST_E2E_PG_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	profile := scriptLiveEnv("TTS_PROFILE", ProfileRussian)
	qa, err := QAProfileFor(profile)
	if err != nil {
		t.Fatal(err)
	}
	show := Show{Name: "Дайджест Хакер Ньюс", Hosts: [2]Host{{"Марина", tts.ServerVoice("vivian")}, {"Олег", tts.ServerVoice("aiden")}}}
	defaultTTS := "https://tts.i.siriusfrk.me/v1"
	if profile == ProfileRussian {
		oleg, err := voices.Parse("ref:ruls-2826")
		if err != nil {
			t.Fatal(err)
		}
		show.Hosts = [2]Host{{"Марина", tts.ServerVoice("albus865")}, {"Олег", oleg}}
		defaultTTS = "https://tts-ru.i.siriusfrk.me/v1"
	}

	// Store: a fresh database, migrated by the production code path.
	dsn := e2eDatabase(t, pgURL)
	st, err := postgres.NewStore(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rec := &e2eStore{Store: st}

	d := domain.Digest{
		Slug:        "2026-09-29-2",
		Title:       "DevDay, который съел подписку: OpenAI меняет правила, а агенты — чужие границы",
		Article:     scriptRealArticle(t),
		URL:         "https://digest.example/digests/2026-09-29-2",
		PeriodStart: time.Now().Add(-14 * time.Hour),
		PeriodEnd:   time.Now(),
	}
	if d.ID, err = st.SaveDigest(ctx, d); err != nil {
		t.Fatal(err)
	}
	const announceID = 777
	if err := st.SetDigestAnnouncement(ctx, d.ID, announceID); err != nil {
		t.Fatal(err)
	}

	// Telegram: a fake Bot API that records the upload.
	tg := &e2eTelegram{msgID: 4242}
	tgSrv := httptest.NewServer(tg)
	defer tgSrv.Close()
	pub := telegram.NewClientWithOptions("E2E-TOKEN", "-100123", "https://digest.example", "", telegram.WithAPIBase(tgSrv.URL))

	// Renderer: the real TTS and whisper.
	ttsURL := scriptLiveEnv("TTS_BASE_URL", defaultTTS)
	whisperURL := scriptLiveEnv("WHISPER_BASE_URL", "https://whisper.i.siriusfrk.me/v1")
	r := NewRenderer(tts.New(ttsURL, "Russian", logger), show, logger, WithQAProfile(qa),
		WithTranscriber(stt.New(whisperURL, "deepdml/faster-whisper-large-v3-turbo-ct2", "ru", logger)))

	dir := os.Getenv("PODCAST_E2E_OUT")
	if dir == "" {
		dir = t.TempDir()
	}
	w := NewWorker(WorkerConfig{Dir: dir, SiteBaseURL: "https://digest.example", Show: show, Location: berlin},
		rec, e2eWriter(t, show, logger), r, pub, logger)
	if path := os.Getenv("PODCAST_E2E_SCRIPT"); path != "" {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		script, err := ParseScript(string(text), show)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("rendering the script in %s (%d turns, %d runes); no LLM", path, script.NumTurns(), script.Runes())
		w.produce = func(ctx context.Context, d domain.Digest, tags audio.Tags, dst string) (Result, error) {
			return ProduceScript(ctx, script, r, tags, dst)
		}
	}

	runCtx, stopWorker := context.WithCancel(ctx)
	stopped := make(chan struct{})
	start := time.Now()
	go func() {
		w.Run(runCtx)
		close(stopped)
	}()
	w.Notify()

	var p domain.Podcast
	for {
		var ok bool
		if p, ok, err = st.DigestPodcast(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		if ok && p.Status == domain.PodcastPublished {
			break
		}
		if ok && p.Status == domain.PodcastFailed || ctx.Err() != nil {
			t.Fatalf("podcast did not publish: %+v", p)
		}
		time.Sleep(time.Second)
	}
	elapsed := time.Since(start)

	// A second wake-up finds nothing to do: no second post.
	w.Notify()
	time.Sleep(2 * time.Second)
	stopWorker()
	<-stopped

	statuses := rec.statusList()
	t.Logf("saved statuses: %v (published after %v)", statuses, elapsed.Round(time.Second))
	if !slices.Equal(statuses, []string{"claim pending", "rendered", "published"}) {
		t.Errorf("transitions %v, want claim → rendered → published", statuses)
	}
	name := "hn-digest-2026-09-29-2.mp3"
	file, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if p.FileName != name || p.TelegramMsgID != 4242 || p.SizeBytes != int64(len(file)) || p.DurationSec < 300 || p.Attempts != 0 || p.LastError != "" {
		t.Errorf("row %+v (file %d bytes)", p, len(file))
	}
	// The store's reads leave the script out; read it directly.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var script string
	if err := conn.QueryRow(ctx, `SELECT script FROM podcasts WHERE digest_id = $1`, d.ID).Scan(&script); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(script, "Марина: ") {
		t.Errorf("stored script starts %q", clip(script, 40))
	}
	jobs, err := st.PodcastQueue(ctx, time.Now().Add(-12*time.Hour), 15*time.Minute, 0)
	if err != nil || len(jobs) != 0 {
		t.Errorf("queue after publishing: %d jobs, %v", len(jobs), err)
	}

	// What reached Telegram.
	up := tg.only(t)
	t.Logf("telegram: sendAudio %s, %d bytes, duration %s, reply_parameters %s, thumbnail %d bytes\ncaption: %s",
		up.fileName, len(up.audio), up.fields["duration"], up.fields["reply_parameters"], len(up.thumb), up.fields["caption"])
	if !bytes.Equal(up.audio, file) || up.fileName != name || up.contentType != "audio/mpeg" {
		t.Errorf("uploaded %s (%s), %d bytes; file %d bytes", up.fileName, up.contentType, len(up.audio), len(file))
	}
	if up.fields["reply_parameters"] != fmt.Sprintf(`{"message_id":%d,"allow_sending_without_reply":true}`, announceID) {
		t.Errorf("reply_parameters %q", up.fields["reply_parameters"])
	}
	wantCaption := EpisodeCaption(d.Title, d.URL, show, time.Duration(p.DurationSec)*time.Second)
	if up.fields["caption"] != wantCaption || up.fields["parse_mode"] != "HTML" || up.fields["chat_id"] != "-100123" ||
		up.fields["title"] != d.Title || up.fields["performer"] != show.Name || up.fields["duration"] != strconv.Itoa(p.DurationSec) ||
		!bytes.Equal(up.thumb, Cover()) {
		t.Errorf("fields %v, thumbnail %d bytes", up.fields, len(up.thumb))
	}

	// The site: the digest advertises the episode, /podcasts serves it with
	// Range support.
	site := httptest.NewServer(web.NewServer(st, nil, nil, "https://digest.example", dir, logger).Handler())
	defer site.Close()
	var detail struct {
		Podcast *struct {
			URL         string `json:"url"`
			DurationSec int    `json:"durationSec"`
			SizeBytes   int64  `json:"sizeBytes"`
		} `json:"podcast"`
	}
	resp, err := http.Get(site.URL + "/api/digests/" + d.Slug)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&detail)
	resp.Body.Close()
	if detail.Podcast == nil || detail.Podcast.URL != "/podcasts/"+name || detail.Podcast.DurationSec != p.DurationSec ||
		detail.Podcast.SizeBytes != int64(len(file)) {
		t.Fatalf("api podcast %+v", detail.Podcast)
	}
	req, _ := http.NewRequest(http.MethodGet, site.URL+detail.Podcast.URL, nil)
	req.Header.Set("Range", "bytes=1000-1999")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	t.Logf("site: GET %s Range bytes=1000-1999 → %d, Content-Range %q, Content-Type %q, %d bytes",
		detail.Podcast.URL, resp.StatusCode, resp.Header.Get("Content-Range"), resp.Header.Get("Content-Type"), len(body))
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Type") != "audio/mpeg" ||
		resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 1000-1999/%d", len(file)) || !bytes.Equal(body, file[1000:2000]) {
		t.Errorf("range response %d %v", resp.StatusCode, resp.Header)
	}
	t.Logf("row: %s, %d s, %d bytes, telegram message %d", p.FileName, p.DurationSec, p.SizeBytes, p.TelegramMsgID)
}

// e2eDatabase creates a throwaway database on the server and drops it after
// the test.
func e2eDatabase(t *testing.T, serverURL string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, serverURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("podcast_e2e_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), serverURL)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// e2eWriter builds the production writer (primary on effort "none", its
// fallback on "low", as pipeline.WriterLLM does) and judge when a key is
// available; with PODCAST_E2E_SCRIPT it is never called.
func e2eWriter(t *testing.T, show Show, logger *slog.Logger) *Writer {
	key := os.Getenv("NEBIUS_API_KEY")
	if key == "" {
		if os.Getenv("PODCAST_E2E_SCRIPT") == "" {
			t.Fatal("set NEBIUS_API_KEY or PODCAST_E2E_SCRIPT")
		}
		return nil
	}
	base := scriptLiveEnv("NEBIUS_BASE_URL", "https://api.tokenfactory.nebius.com/v1")
	fallback := scriptLiveEnv("FALLBACK_MODEL", "zai-org/GLM-5.3")
	opts := func(effort string) []openaicompat.Option {
		return []openaicompat.Option{openaicompat.WithReasoningEffort(effort), openaicompat.WithMaxTokens(openaicompat.DefaultMaxTokens)}
	}
	build := func(id, effort string) adkmodel.LLM {
		return openaicompat.NewFallback(openaicompat.New(key, id, base, opts(effort)...),
			openaicompat.New(key, fallback, base, opts("low")...), logger)
	}
	return NewWriter(build(scriptLiveEnv("NEBIUS_MODEL", "deepseek-ai/DeepSeek-V4-Flash-0731"), "none"),
		build(scriptLiveEnv("JUDGE_MODEL", "MiniMaxAI/MiniMax-M3"), "low"), show, "Russian", logger)
}

// e2eStore records every claim ("claim <status>") and the status of every
// save the worker makes.
type e2eStore struct {
	*postgres.Store
	mu       sync.Mutex
	statuses []string
}

func (s *e2eStore) ClaimPodcast(ctx context.Context, digestID int64, lease time.Duration) (domain.Podcast, bool, error) {
	p, ok, err := s.Store.ClaimPodcast(ctx, digestID, lease)
	if ok {
		s.mu.Lock()
		s.statuses = append(s.statuses, "claim "+p.Status)
		s.mu.Unlock()
	}
	return p, ok, err
}

func (s *e2eStore) SavePodcast(ctx context.Context, p domain.Podcast, retryIn time.Duration) error {
	s.mu.Lock()
	s.statuses = append(s.statuses, p.Status)
	s.mu.Unlock()
	return s.Store.SavePodcast(ctx, p, retryIn)
}

func (s *e2eStore) statusList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.statuses)
}

type e2eUpload struct {
	fields      map[string]string
	fileName    string
	contentType string
	audio       []byte
	thumb       []byte
}

// e2eTelegram is a fake Bot API: sendAudio uploads are parsed and kept.
type e2eTelegram struct {
	mu      sync.Mutex
	msgID   int64
	uploads []e2eUpload
}

func (f *e2eTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/sendAudio") {
		http.Error(w, `{"ok":false,"description":"unexpected method"}`, http.StatusNotFound)
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		http.Error(w, `{"ok":false,"description":"bad multipart"}`, http.StatusBadRequest)
		return
	}
	up := e2eUpload{fields: map[string]string{}}
	for k, v := range r.MultipartForm.Value {
		up.fields[k] = v[0]
	}
	read := func(field string) ([]byte, string, string) {
		fhs := r.MultipartForm.File[field]
		if len(fhs) == 0 {
			return nil, "", ""
		}
		fh, err := fhs[0].Open()
		if err != nil {
			return nil, "", ""
		}
		defer fh.Close()
		b, _ := io.ReadAll(fh)
		return b, fhs[0].Filename, fhs[0].Header.Get("Content-Type")
	}
	up.audio, up.fileName, up.contentType = read("audio")
	up.thumb, _, _ = read("thumbnail")
	f.mu.Lock()
	f.uploads = append(f.uploads, up)
	f.mu.Unlock()
	fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, f.msgID)
}

func (f *e2eTelegram) only(t *testing.T) e2eUpload {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.uploads) != 1 {
		t.Fatalf("telegram got %d uploads, want exactly 1", len(f.uploads))
	}
	up := f.uploads[0]
	t.Logf("telegram audio sha256 %x", sha256.Sum256(up.audio))
	return up
}
