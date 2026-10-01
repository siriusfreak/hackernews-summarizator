package main

import (
	"bytes"
	"context"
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

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/podcast/pipeline"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store/postgres"
)

// The E2E story: Flock's surveillance-camera map, one of the fixture stories
// exported from production, and the channel post it is pretended to have.
const (
	e2eSource   = "hackernews"
	e2eStoryID  = "49884363"
	e2ePostID   = 555
	e2eChat     = -100123
	e2eUser     = 42
	e2eToken    = "E2E-TOKEN"
	e2eSite     = "https://digest.example"
	e2eSlug     = "story-hackernews-49884363"
	e2eCallback = "rs:hackernews:49884363"
)

// The toasts the design fixes (design-phase2.md): the bot must answer with
// exactly these.
const (
	e2eToastCreated = "Готовлю разбор и подкаст — обычно 10–15 минут. Ответ появится под этим постом."
	e2eToastDone    = "Разбор готов — кнопка под постом ведёт на него."
)

// TestE2EResearch runs the deep dive from a press of the button under a
// channel post to the episode under its announcement, through main's own
// wiring (build and start): the real bot listener, research service and
// worker, digest generator, podcast worker and site, the production models
// and Tavily, the real TTS, whisper and ffmpeg, a throwaway Postgres
// database migrated by the store. Only Telegram is fake: a Bot API stand-in
// hands the bot one callback_query and records every call. Opt-in: it costs
// real tokens, searches and GPU time, and takes 10–20 minutes.
//
//	docker run -d --rm --name research-e2e-pg -e POSTGRES_PASSWORD=postgres -p 55443:5432 postgres:16-alpine
//	RESEARCH_E2E=1 RESEARCH_E2E_PG_URL=postgres://postgres:postgres@localhost:55443/postgres?sslmode=disable \
//	  RESEARCH_E2E_FIXTURE=stories.json NEBIUS_API_KEY=… TAVILY_API_KEY=… \
//	  [NEBIUS_BASE_URL=…] [TTS_BASE_URL=…] [WHISPER_BASE_URL=…] [RESEARCH_E2E_OUT=dir] \
//	  go test -run TestE2EResearch -timeout 60m -v ./cmd/summarizator/
//
// RESEARCH_E2E_OUT keeps the article, the script, the MP3, the timeline, the
// Telegram calls and the log.
func TestE2EResearch(t *testing.T) {
	if os.Getenv("RESEARCH_E2E") != "1" {
		t.Skip("set RESEARCH_E2E=1 (with RESEARCH_E2E_PG_URL, RESEARCH_E2E_FIXTURE and the API keys) to run the research end to end")
	}
	pgURL, fixture := os.Getenv("RESEARCH_E2E_PG_URL"), os.Getenv("RESEARCH_E2E_FIXTURE")
	nebiusKey, tavilyKey := os.Getenv("NEBIUS_API_KEY"), os.Getenv("TAVILY_API_KEY")
	if pgURL == "" || fixture == "" || nebiusKey == "" || tavilyKey == "" {
		t.Fatal("RESEARCH_E2E_PG_URL, RESEARCH_E2E_FIXTURE, NEBIUS_API_KEY and TAVILY_API_KEY are all required")
	}
	out := os.Getenv("RESEARCH_E2E_OUT")
	if out == "" {
		out = t.TempDir()
	} else if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	story := e2eFixtureStory(t, fixture)
	story.TelegramMsgID = e2ePostID

	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Minute)
	defer cancel()

	// Telegram: the fake Bot API. The token is not a real one either, so a
	// call that somehow missed the fake could not post anywhere.
	tg := newFakeBotAPI(e2eToken)
	tgSrv := httptest.NewServer(tg)
	defer tgSrv.Close()

	// The service's configuration, through the production loader.
	dsn := e2eDatabase(t, pgURL)
	cfg := loadConfig(t, map[string]string{
		"NEBIUS_API_KEY":   nebiusKey,
		"TAVILY_API_KEY":   tavilyKey,
		"NEBIUS_BASE_URL":  envOr("NEBIUS_BASE_URL", "https://api.tokenfactory.nebius.com/v1"),
		"TELEGRAM_TOKEN":   e2eToken,
		"TELEGRAM_CHAT_ID": strconv.Itoa(e2eChat),
		"DATABASE_URL":     dsn,
		"SITE_BASE_URL":    e2eSite,
		"DIGEST_ENABLED":   "false", // no scheduled daily run in the middle of the test
		"PODCAST_ENABLED":  "true",
		"PODCAST_DIR":      out,
		"TTS_PROFILE":      envOr("TTS_PROFILE", "ru"),
		"TTS_BASE_URL":     envOr("TTS_BASE_URL", "https://tts-ru.i.siriusfrk.me/v1"),
		"WHISPER_BASE_URL": envOr("WHISPER_BASE_URL", "https://whisper.i.siriusfrk.me/v1"),
		"RESEARCH_ENABLED": "true",
	})

	logFile, err := os.Create(filepath.Join(out, "e2e.log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	tl := &timeline{first: map[string]time.Time{}, attrs: map[string]string{}}
	logger := slog.New(timelineHandler{next: teeHandler{
		slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}),
		slog.NewJSONHandler(logFile, &slog.HandlerOptions{Level: slog.LevelDebug}),
	}, tl: tl})

	st, err := postgres.NewStore(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed: the story as the feed stored it after posting it (message 555),
	// and a daily digest from two days ago — outside the podcast's lookback,
	// so the only episode is the deep dive's — which LastDigestAt must keep
	// reporting after the deep dive is stored.
	if err := st.MarkProcessed(ctx, story); err != nil {
		t.Fatal(err)
	}
	daily := domain.Digest{Slug: "2026-09-28-1", Title: "Дневной выпуск", Article: "Вступление.\n\n## Раздел\n\nТекст.",
		URL: e2eSite + "/digests/2026-09-28-1", PeriodStart: time.Now().Add(-3 * 24 * time.Hour), PeriodEnd: time.Now().Add(-2 * 24 * time.Hour)}
	if daily.ID, err = st.SaveDigest(ctx, daily); err != nil {
		t.Fatal(err)
	}
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	if _, err := db.Exec(ctx, `UPDATE digests SET published_at = NOW() - interval '2 days' WHERE id = $1`, daily.ID); err != nil {
		t.Fatal(err)
	}
	lastBefore, okBefore, err := st.LastDigestAt(ctx)
	if err != nil || !okBefore {
		t.Fatalf("LastDigestAt before: %v %v", okBefore, err)
	}

	// The service, wired by main.
	a, err := build(cfg, st, logger, telegram.WithAPIBase(tgSrv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if a.publisher.APIBase() != tgSrv.URL || a.bot == nil || a.researchWorker == nil || a.podcast == nil || a.digest == nil {
		t.Fatalf("wiring: api %s, bot %v, research worker %v, podcast %v, digest %v",
			a.publisher.APIBase(), a.bot != nil, a.researchWorker != nil, a.podcast != nil, a.digest != nil)
	}
	site := httptest.NewServer(a.web)
	defer site.Close()

	runCtx, stop := context.WithCancel(ctx)
	wait := a.start(runCtx)
	stopped := false
	shutdown := func() {
		if !stopped {
			stopped = true
			stop()
			wait()
		}
	}
	defer shutdown()

	// 1. The press.
	tg.press("e2e-press-1", e2eUser, e2eChat, e2ePostID, e2eCallback)
	ack := tg.waitCall(ctx, t, "answerCallbackQuery", 1, 30*time.Second)
	pressed := tg.delivered(1)
	t.Logf("press answered %v after getUpdates delivered it: %q", ack.At.Sub(pressed).Round(time.Millisecond), str(ack.Body, "text"))
	if str(ack.Body, "callback_query_id") != "e2e-press-1" || str(ack.Body, "text") != e2eToastCreated || ack.Body["show_alert"] != nil {
		t.Errorf("first answer %v", ack.Body)
	}
	if ack.At.Sub(pressed) > 10*time.Second {
		t.Errorf("the toast took %v; Telegram drops it after ~15 s", ack.At.Sub(pressed))
	}
	if _, allowed, _ := tg.pollState(); !slices.Contains(allowed, "callback_query") {
		t.Errorf("getUpdates allowed_updates %v", allowed)
	}

	// 2. The research: queued → running → done.
	req := waitResearch(ctx, t, st)
	d, prev, next, err := st.DigestBySlug(ctx, e2eSlug)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("deep dive: %q, %d words, %d sources, announcement %d", d.Title, len(strings.Fields(d.Article)), len(d.Sources), d.AnnounceMessageID)
	if req.DigestID != d.ID || req.DigestSlug != e2eSlug || req.Attempts != 1 || req.RequestedVia != domain.ResearchViaTelegram || req.RequesterID != e2eUser {
		t.Errorf("request %+v", req)
	}
	if d.Kind != domain.DigestStory || d.StorySource != e2eSource || d.StoryExternalID != e2eStoryID ||
		d.URL != e2eSite+"/digests/"+e2eSlug || d.AnnounceMessageID != tg.sendMessageID || prev != nil || next != nil {
		t.Errorf("digest kind %q story %s/%s url %s announce %d prev %v next %v",
			d.Kind, d.StorySource, d.StoryExternalID, d.URL, d.AnnounceMessageID, prev, next)
	}
	if n := strings.Count(d.Article, "\n## "); n != 4 || !strings.Contains(d.Article, "## Что это значит дальше") {
		t.Errorf("article has %d \"## \" headings, want 3 sections and the outro", n)
	}

	// The announcement: a reply to the story's post, linking the article
	// and promising the podcast (only a registered OnPublished hook — the
	// podcast worker's Notify — makes RunStory promise it).
	announce := tg.waitCall(ctx, t, "sendMessage", 1, time.Minute)
	text := str(announce.Body, "text")
	wantEnd := `<a href="` + e2eSite + `/digests/` + e2eSlug + `">Читать разбор →</a>` + "\nПодкаст будет здесь через несколько минут."
	if num(announce.Body, "reply_parameters", "message_id") != e2ePostID || dig(announce.Body, "reply_parameters", "allow_sending_without_reply") != true ||
		str(announce.Body, "chat_id") != strconv.Itoa(e2eChat) || str(announce.Body, "parse_mode") != "HTML" ||
		!strings.HasPrefix(text, "📖 Разбор\n<b>"+htmlEscape(d.Title)+"</b>\n\n") || !strings.HasSuffix(text, wantEnd) {
		t.Errorf("announcement %v", announce.Body)
	}
	if announce.Body["reply_markup"] != nil {
		t.Errorf("the announcement carries a keyboard: %v", announce.Body["reply_markup"])
	}

	// The post's button becomes the link to the article.
	wantMarkup := map[string]any{"inline_keyboard": []any{[]any{map[string]any{"text": "📖 Разбор", "url": e2eSite + "/digests/" + e2eSlug}}}}
	relink := tg.waitCall(ctx, t, "editMessageReplyMarkup", 1, time.Minute)
	if num(relink.Body, "message_id") != e2ePostID || str(relink.Body, "chat_id") != strconv.Itoa(e2eChat) ||
		!jsonEqual(relink.Body["reply_markup"], wantMarkup) {
		t.Errorf("button edit %v", relink.Body)
	}

	// 3. The episode, as a silent reply to the announcement.
	p := waitPodcast(ctx, t, st, d.ID)
	upload := tg.waitCall(ctx, t, "sendAudio", 1, time.Minute)
	name := podcast.FileName(d)
	mp3, err := os.ReadFile(filepath.Join(out, name))
	if err != nil {
		t.Fatal(err)
	}
	show, err := pipeline.ShowFrom(cfg)
	if err != nil {
		t.Fatal(err)
	}
	wantCaption := podcast.FramingFor(domain.DigestStory).Caption(d.Title, d.URL, show, time.Duration(p.DurationSec)*time.Second)
	f := upload.Fields
	t.Logf("episode: %s, %d s, %d bytes; caption %q", name, p.DurationSec, len(mp3), f["caption"])
	if f["reply_parameters"] != fmt.Sprintf(`{"message_id":%d,"allow_sending_without_reply":true}`, tg.sendMessageID) ||
		f["disable_notification"] != "true" || f["chat_id"] != strconv.Itoa(e2eChat) || f["caption"] != wantCaption ||
		f["parse_mode"] != "HTML" || f["title"] != d.Title || f["performer"] != show.Name || f["duration"] != strconv.Itoa(p.DurationSec) {
		t.Errorf("sendAudio fields %v", f)
	}
	if !strings.Contains(f["caption"], "разбирают историю") {
		t.Errorf("caption is not the story's: %q", f["caption"])
	}
	if au := upload.Files["audio"]; !bytes.Equal(au.Data, mp3) || au.Name != name || au.ContentType != "audio/mpeg" {
		t.Errorf("uploaded %s (%s), %d bytes; file %d bytes", au.Name, au.ContentType, len(au.Data), len(mp3))
	}
	if !bytes.Equal(upload.Files["thumbnail"].Data, podcast.Cover()) {
		t.Error("the thumbnail is not the cover")
	}
	if p.FileName != name || p.TelegramMsgID != tg.sendAudioID || p.SizeBytes != int64(len(mp3)) || p.DurationSec < 240 {
		t.Errorf("podcast row %+v", p)
	}

	// 4. The site.
	var storyResp struct {
		Research *struct {
			Status     string `json:"status"`
			DigestSlug string `json:"digestSlug"`
		} `json:"research"`
		ResearchEnabled bool `json:"researchEnabled"`
	}
	getJSON(t, site.URL+"/api/stories/"+e2eSource+"/"+e2eStoryID, http.StatusOK, &storyResp)
	if storyResp.Research == nil || storyResp.Research.Status != domain.ResearchDone || storyResp.Research.DigestSlug != e2eSlug || !storyResp.ResearchEnabled {
		t.Errorf("story page research %+v, enabled %v", storyResp.Research, storyResp.ResearchEnabled)
	}
	var digestResp struct {
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Story *struct {
			Source     string `json:"source"`
			ExternalID string `json:"externalId"`
			Title      string `json:"title"`
		} `json:"story"`
		Podcast *struct {
			URL         string `json:"url"`
			DurationSec int    `json:"durationSec"`
			SizeBytes   int64  `json:"sizeBytes"`
		} `json:"podcast"`
		Prev, Next any
	}
	getJSON(t, site.URL+"/api/digests/"+e2eSlug, http.StatusOK, &digestResp)
	if digestResp.Kind != domain.DigestStory || digestResp.Story == nil || digestResp.Story.Source != e2eSource ||
		digestResp.Story.ExternalID != e2eStoryID || digestResp.Story.Title != story.Title || digestResp.Prev != nil || digestResp.Next != nil {
		t.Errorf("digest page: kind %q story %+v prev %v next %v", digestResp.Kind, digestResp.Story, digestResp.Prev, digestResp.Next)
	}
	if digestResp.Podcast == nil || digestResp.Podcast.URL != "/podcasts/"+name || digestResp.Podcast.DurationSec != p.DurationSec ||
		digestResp.Podcast.SizeBytes != int64(len(mp3)) {
		t.Errorf("digest page podcast %+v", digestResp.Podcast)
	}
	resp, err := http.Get(site.URL + "/podcasts/" + name)
	if err != nil {
		t.Fatal(err)
	}
	served, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/mpeg" || !bytes.Equal(served, mp3) {
		t.Errorf("GET /podcasts/%s: %d %s, %d bytes", name, resp.StatusCode, resp.Header.Get("Content-Type"), len(served))
	}
	// The archive lists daily digests only.
	var archive struct {
		Items []struct {
			Slug string `json:"slug"`
		} `json:"items"`
		Total int `json:"total"`
	}
	getJSON(t, site.URL+"/api/digests", http.StatusOK, &archive)
	if archive.Total != 1 || len(archive.Items) != 1 || archive.Items[0].Slug != daily.Slug {
		t.Errorf("archive %+v", archive)
	}

	// 5. A second press and an order from the site create nothing: both
	// report the deep dive done, the press puts the link back on the post.
	tg.press("e2e-press-2", e2eUser, e2eChat, e2ePostID, e2eCallback)
	ack2 := tg.waitCall(ctx, t, "answerCallbackQuery", 2, 30*time.Second)
	if str(ack2.Body, "callback_query_id") != "e2e-press-2" || str(ack2.Body, "text") != e2eToastDone {
		t.Errorf("second answer %v", ack2.Body)
	}
	relink2 := tg.waitCall(ctx, t, "editMessageReplyMarkup", 2, 30*time.Second)
	if num(relink2.Body, "message_id") != e2ePostID || !jsonEqual(relink2.Body["reply_markup"], wantMarkup) {
		t.Errorf("second button edit %v", relink2.Body)
	}
	var order struct {
		Research *struct {
			Status     string `json:"status"`
			DigestSlug string `json:"digestSlug"`
		} `json:"research"`
	}
	postJSON(t, site.URL+"/api/stories/"+e2eSource+"/"+e2eStoryID+"/research", http.StatusOK, &order)
	if order.Research == nil || order.Research.Status != domain.ResearchDone || order.Research.DigestSlug != e2eSlug {
		t.Errorf("site order of a done deep dive: %+v", order.Research)
	}
	time.Sleep(3 * time.Second) // anything a stray wake-up would start, it starts now
	counts := map[string]int{}
	for table, query := range map[string]string{
		"research_requests":    `SELECT count(*) FROM research_requests`,
		"research_request_log": `SELECT count(*) FROM research_request_log`,
		"story digests":        `SELECT count(*) FROM digests WHERE kind = 'story'`,
		"podcasts":             `SELECT count(*) FROM podcasts`,
	} {
		var n int
		if err := db.QueryRow(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		counts[table] = n
		if n != 1 {
			t.Errorf("%s: %d rows, want 1", table, n)
		}
	}
	after, _, _ := st.ResearchFor(ctx, e2eSource, e2eStoryID)
	if after.Status != domain.ResearchDone || after.Attempts != 1 {
		t.Errorf("request after the second press %+v", after)
	}
	if got := tg.methods(); !slices.Equal(got, []string{"answerCallbackQuery", "sendMessage", "editMessageReplyMarkup", "sendAudio", "answerCallbackQuery", "editMessageReplyMarkup"}) &&
		!slices.Equal(got, []string{"answerCallbackQuery", "sendMessage", "editMessageReplyMarkup", "sendAudio", "editMessageReplyMarkup", "answerCallbackQuery"}) {
		t.Errorf("telegram calls %v", got)
	}
	if _, _, bad := tg.pollState(); len(bad) > 0 {
		t.Errorf("requests outside the Bot API: %v", bad)
	}

	// 6. The daily schedule does not see the deep dive.
	lastAfter, okAfter, err := st.LastDigestAt(ctx)
	if err != nil || !okAfter || !lastAfter.Equal(lastBefore) {
		t.Errorf("LastDigestAt %v (%v, %v), was %v", lastAfter, okAfter, err, lastBefore)
	}

	shutdown()

	// Keep what the run produced.
	var script string
	if err := db.QueryRow(ctx, `SELECT script FROM podcasts WHERE digest_id = $1`, d.ID).Scan(&script); err != nil {
		t.Fatal(err)
	}
	var article strings.Builder
	fmt.Fprintf(&article, "%s\n\n%s\n\n## Источники\n", d.Title, d.Article)
	for _, s := range d.Sources {
		fmt.Fprintf(&article, "- %s — %s\n", s.Title, s.URL)
	}
	fmt.Fprintf(&article, "\n## Ответ под постом %d (HTML)\n%s\n\n## Подпись к подкасту (HTML)\n%s\n", e2ePostID, text, f["caption"])
	writeOut(t, out, "article.txt", article.String())
	writeOut(t, out, "script.txt", script+"\n")
	writeOut(t, out, "telegram_calls.json", tg.dump())
	report := tl.report(pressed, []stage{
		{"press delivered by getUpdates", pressed},
		{"toast answered (answerCallbackQuery)", ack.At},
		{"research claimed", tl.at("research: started")},
		{"article and discussion fetched", tl.at("digest: story research: building")},
		{"outline ready", tl.at("digest: story outline ready")},
		{"article stored", tl.at("digest: story research saved")},
		{"announced under the post (sendMessage)", announce.At},
		{"request done", tl.at("research: done")},
		{"post button turned into the link", relink.At},
		{"podcast job started", tl.at("podcast: rendering")},
		{"script ready", tl.at("podcast: script ready")},
		{"audio synthesized", tl.at("podcast: audio rendered")},
		{"mp3 encoded", tl.at("podcast: rendered")},
		{"episode sent (sendAudio)", upload.At},
		{"episode recorded published", tl.at("podcast: published")},
	}, counts)
	writeOut(t, out, "timeline.txt", report)
	t.Log("\n" + report)
}

// waitResearch polls the story's request until it is done. An attempt that
// fails is reported at once: the retry waits out a 10-minute backoff.
func waitResearch(ctx context.Context, t *testing.T, st *postgres.Store) domain.ResearchRequest {
	t.Helper()
	status := ""
	for {
		req, ok, err := st.ResearchFor(ctx, e2eSource, e2eStoryID)
		if err != nil {
			t.Fatal(err)
		}
		if ok && req.Status != status {
			t.Logf("research: %s (attempt %d)", req.Status, req.Attempts)
			status = req.Status
		}
		switch {
		case ok && req.Status == domain.ResearchDone:
			return req
		case ok && (req.Status == domain.ResearchFailed || req.LastError != ""):
			t.Fatalf("research attempt failed: %+v", req)
		case ctx.Err() != nil:
			t.Fatalf("research not done in time: %+v", req)
		}
		time.Sleep(2 * time.Second)
	}
}

// waitPodcast polls the episode until it is published.
func waitPodcast(ctx context.Context, t *testing.T, st *postgres.Store, digestID int64) domain.Podcast {
	t.Helper()
	lastErr := ""
	for {
		p, ok, err := st.DigestPodcast(ctx, digestID)
		if err != nil {
			t.Fatal(err)
		}
		if ok && p.LastError != lastErr {
			t.Logf("podcast attempt failed, the worker retries: %s", p.LastError)
			lastErr = p.LastError
		}
		switch {
		case ok && p.Status == domain.PodcastPublished:
			return p
		case ok && p.Status == domain.PodcastFailed:
			t.Fatalf("podcast failed: %+v", p)
		case ctx.Err() != nil:
			t.Fatalf("podcast not published in time: %+v", p)
		}
		time.Sleep(2 * time.Second)
	}
}

// e2eDatabase creates a throwaway database on the server serverURL points at
// and drops it after the test.
func e2eDatabase(t *testing.T, serverURL string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, serverURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("research_e2e_%d", time.Now().UnixNano())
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

// e2eFixtureStory reads the E2E story from a fixture file (stories exported
// from production, in the shape cmd/digestdry reads).
func e2eFixtureStory(t *testing.T, path string) domain.Summary {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stories []struct {
		SourceName  string    `json:"source_name"`
		ExternalID  string    `json:"external_id"`
		Title       string    `json:"title"`
		ArticleURL  string    `json:"article_url"`
		DiscussURL  string    `json:"discuss_url"`
		Summary     string    `json:"summary"`
		Score       int       `json:"score"`
		NumComments int       `json:"num_comments"`
		Tags        []string  `json:"tags"`
		ProcessedAt time.Time `json:"processed_at"`
	}
	if err := json.Unmarshal(raw, &stories); err != nil {
		t.Fatal(err)
	}
	for _, s := range stories {
		if s.SourceName == e2eSource && s.ExternalID == e2eStoryID {
			return domain.Summary{StoryID: s.ExternalID, SourceName: s.SourceName, Title: s.Title,
				ArticleURL: s.ArticleURL, DiscussURL: s.DiscussURL, Text: s.Summary, Tags: s.Tags,
				Score: s.Score, NumComments: s.NumComments, GeneratedAt: s.ProcessedAt}
		}
	}
	t.Fatalf("no story %s:%s in %s", e2eSource, e2eStoryID, path)
	return domain.Summary{}
}

func getJSON(t *testing.T, u string, code int, v any) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	decodeResponse(t, "GET "+u, resp, code, v)
}

func postJSON(t *testing.T, u string, code int, v any) {
	t.Helper()
	resp, err := http.Post(u, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	decodeResponse(t, "POST "+u, resp, code, v)
}

func decodeResponse(t *testing.T, what string, resp *http.Response, code int, v any) {
	t.Helper()
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != code {
		t.Fatalf("%s: %d, want %d: %s", what, resp.StatusCode, code, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("%s: %v: %s", what, err, body)
	}
}

func jsonEqual(a, b any) bool {
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ja, jb)
}

// htmlEscape is the escaping of the digest's announcement.
func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func writeOut(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// dump is the recorded calls as JSON, the uploads without their bytes.
func (f *fakeBotAPI) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	type file struct {
		Name, ContentType string
		Bytes             int
	}
	type call struct {
		Method string
		At     time.Time
		Body   map[string]any    `json:",omitempty"`
		Fields map[string]string `json:",omitempty"`
		Files  map[string]file   `json:",omitempty"`
	}
	var out []call
	for _, c := range f.calls {
		cc := call{Method: c.Method, At: c.At, Body: c.Body, Fields: c.Fields}
		for k, v := range c.Files {
			if cc.Files == nil {
				cc.Files = map[string]file{}
			}
			cc.Files[k] = file{v.Name, v.ContentType, len(v.Data)}
		}
		out = append(out, cc)
	}
	b, _ := json.MarshalIndent(map[string]any{"polls": f.polls, "calls": out}, "", "  ")
	return string(b) + "\n"
}

// timeline notes when each log message was first logged, and the attributes
// it carried, for the stage timings of the report.
type timeline struct {
	mu    sync.Mutex
	first map[string]time.Time
	attrs map[string]string
}

func (tl *timeline) note(r slog.Record, pre []slog.Attr) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if _, seen := tl.first[r.Message]; seen {
		return
	}
	tl.first[r.Message] = r.Time
	var b strings.Builder
	for _, a := range pre {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
	}
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		return true
	})
	tl.attrs[r.Message] = b.String()
}

func (tl *timeline) at(msg string) time.Time {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return tl.first[msg]
}

type stage struct {
	name string
	at   time.Time
}

func (tl *timeline) report(start time.Time, stages []stage, counts map[string]int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-42s %9s %9s\n", "stage", "since", "step")
	prev := start
	for _, s := range stages {
		if s.at.IsZero() {
			fmt.Fprintf(&b, "%-42s %9s %9s\n", s.name, "-", "-")
			continue
		}
		fmt.Fprintf(&b, "%-42s %9s %9s\n", s.name, s.at.Sub(start).Round(time.Second), s.at.Sub(prev).Round(time.Second))
		prev = s.at
	}
	b.WriteString("\n")
	for _, msg := range []string{"digest: story research: building", "digest: story outline ready", "digest: story research saved",
		"research: done", "podcast: script ready", "podcast: audio rendered", "podcast: rendered", "podcast: published"} {
		tl.mu.Lock()
		fmt.Fprintf(&b, "%s:%s\n", msg, tl.attrs[msg])
		tl.mu.Unlock()
	}
	fmt.Fprintf(&b, "\nrows after the second press: %v\n", counts)
	return b.String()
}

// timelineHandler feeds the timeline and passes every record on; loggers
// derived with With share the timeline.
type timelineHandler struct {
	next slog.Handler
	tl   *timeline
	pre  []slog.Attr
}

func (h timelineHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h timelineHandler) Handle(ctx context.Context, r slog.Record) error {
	h.tl.note(r, h.pre)
	return h.next.Handle(ctx, r)
}

func (h timelineHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return timelineHandler{h.next.WithAttrs(as), h.tl, append(slices.Clone(h.pre), as...)}
}

func (h timelineHandler) WithGroup(name string) slog.Handler {
	return timelineHandler{h.next.WithGroup(name), h.tl, h.pre}
}

// teeHandler writes every record to each handler.
type teeHandler []slog.Handler

func (t teeHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t teeHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range t {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make(teeHandler, len(t))
	for i, h := range t {
		out[i] = h.WithAttrs(as)
	}
	return out
}

func (t teeHandler) WithGroup(name string) slog.Handler {
	out := make(teeHandler, len(t))
	for i, h := range t {
		out[i] = h.WithGroup(name)
	}
	return out
}
