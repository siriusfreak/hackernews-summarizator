package podcast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/tts"
)

func TestCoverFitsTelegramThumbnailLimits(t *testing.T) {
	c := Cover()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(c))
	if err != nil {
		t.Fatalf("cover is not a JPEG: %v", err)
	}
	if cfg.Width > 320 || cfg.Height > 320 || len(c) > 200<<10 {
		t.Errorf("cover %dx%d, %d bytes; Telegram wants ≤ 320×320 and ≤ 200 kB", cfg.Width, cfg.Height, len(c))
	}
	c[0] = 0
	if Cover()[0] == 0 {
		t.Error("Cover hands out the embedded bytes themselves")
	}
}

func TestEpisodeTags(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	d := domain.Digest{Title: "Заголовок", URL: "https://digest.example/digests/x",
		PublishedAt: time.Date(2026, 9, 29, 22, 30, 0, 0, time.UTC)} // 00:30 on the 30th in Berlin
	tags := EpisodeTags(d, "Шоу", berlin)
	if tags.Title != "Заголовок" || tags.Artist != "Шоу" || tags.Album != "Шоу" || tags.Date != "2026-09-30" ||
		tags.Comment != d.URL || len(tags.Cover) == 0 {
		t.Errorf("tags %+v", tags)
	}
	if got := EpisodeTags(d, "Шоу", nil).Date; got != "2026-09-29" {
		t.Errorf("UTC date %q", got)
	}
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
}

func produceScript() Script {
	return Script{Segments: []Segment{
		{Turns: []Turn{{Host: 0, Text: renderSentence}, {Host: 1, Text: renderLine(1)}}},
		{Turns: []Turn{{Host: 0, Text: renderLine(2)}}},
	}}
}

func TestProduceScriptWritesTheMP3Atomically(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "hn-digest-2026-09-29-2.mp3")
	fake := newRenderFakeTTS()
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))
	tags := EpisodeTags(domain.Digest{Title: "Выпуск «тест»", URL: "https://digest.example/digests/x",
		PublishedAt: time.Date(2026, 9, 29, 18, 8, 0, 0, time.UTC)}, "Дайджест Хакер Ньюс", time.UTC)

	res, err := ProduceScript(context.Background(), produceScript(), r, tags, dst)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if res.SizeBytes != st.Size() || res.SizeBytes == 0 {
		t.Errorf("size %d, file %d", res.SizeBytes, st.Size())
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644 (the site reads it)", st.Mode().Perm())
	}
	if res.Duration != res.RenderStats.Duration || res.Duration < 10*time.Second {
		t.Errorf("duration %v, render %v", res.Duration, res.RenderStats.Duration)
	}
	if res.RenderTime <= 0 || res.EncodeTime <= 0 || res.Script.NumTurns() != 3 {
		t.Errorf("result %+v", res)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory holds %v, want only the episode", names)
	}

	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
		"format=duration:format_tags=title,artist,album,date,comment:stream=codec_name,sample_rate,channels",
		"-of", "json", dst).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var probe struct {
		Streams []struct {
			CodecName  string `json:"codec_name"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe.Streams) != 2 || probe.Streams[0].CodecName != "mp3" || probe.Streams[0].SampleRate != "44100" ||
		probe.Streams[0].Channels != 1 || probe.Streams[1].CodecName != "mjpeg" {
		t.Errorf("streams %+v", probe.Streams)
	}
	if tg := probe.Format.Tags; tg["title"] != "Выпуск «тест»" || tg["artist"] != "Дайджест Хакер Ньюс" ||
		tg["album"] != "Дайджест Хакер Ньюс" || tg["date"] != "2026-09-29" || tg["comment"] != "https://digest.example/digests/x" {
		t.Errorf("tags %v", tg)
	}
}

func TestProduceScriptLeavesNothingOnFailure(t *testing.T) {
	needFFmpeg(t)
	cases := []struct {
		name string
		set  func(f *renderFakeTTS)
		dst  func(dir string) string
		is   error
	}{
		{
			name: "tts down",
			set:  func(f *renderFakeTTS) { f.takes[speechText(renderSentence)] = []renderTake{{kind: "unavailable"}} },
			dst:  func(dir string) string { return filepath.Join(dir, "x.mp3") },
			is:   tts.ErrUnavailable,
		},
		{
			name: "cancelled",
			set:  func(f *renderFakeTTS) {},
			dst:  func(dir string) string { return filepath.Join(dir, "x.mp3") },
			is:   context.Canceled,
		},
		{
			name: "no such directory",
			set:  func(f *renderFakeTTS) {},
			dst:  func(dir string) string { return filepath.Join(dir, "missing", "x.mp3") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fake := newRenderFakeTTS()
			tc.set(fake)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.is == context.Canceled {
				cancel()
			}
			res, err := ProduceScript(ctx, produceScript(), NewRenderer(fake, renderShow, renderLogger()), EpisodeTags(domain.Digest{}, "Шоу", nil), tc.dst(dir))
			if err == nil {
				t.Fatal("no error")
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("err = %v, want %v", err, tc.is)
			}
			if res.Script.NumTurns() != 3 {
				t.Error("the script is not reported with the failure")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("left %d files behind", len(entries))
			}
		})
	}
}

func TestProduceWritesThenRenders(t *testing.T) {
	needFFmpeg(t)
	dialogue := "A: Привет, сегодня разбираем новую версию компилятора и то, как она ускоряет сборку.\n" +
		"B: Да, и заодно поговорим о тестах, которые теперь проходят заметно быстрее обычного.\n" +
		"A: Начнём с главного: разработчики обещают стабильность и меньше сюрпризов при обновлении.\n" +
		"B: Звучит неплохо, но посмотрим, что скажут люди, которые уже попробовали новую версию.\n" +
		"A: Первые отзывы в целом спокойные, хотя кто-то жалуется на медленную документацию.\n" +
		"B: Документация всегда отстаёт, это почти закон природы для любого большого проекта.\n" +
		"A: Справедливо. Давай тогда перейдём к подробностям и разберём всё по порядку.\n" +
		"B: Давай, только без спешки, чтобы слушатели успевали за нами следить.\n"
	llm := &scriptFakeLLM{name: "writer", reply: func(string) (string, genai.FinishReason, error) {
		return dialogue, genai.FinishReasonStop, nil
	}}
	w := NewWriter(llm, nil, renderShow, "Russian", renderLogger())
	fake := newRenderFakeTTS()
	r := NewRenderer(fake, renderShow, renderLogger())
	dst := filepath.Join(t.TempDir(), "x.mp3")

	res, err := Produce(context.Background(), scriptTestDigest(), w, r, EpisodeTags(scriptTestDigest(), "Шоу", nil), dst)
	if err != nil {
		t.Fatal(err)
	}
	if res.WriteStats.WriterCalls == 0 || res.WriteTime <= 0 || res.Script.NumTurns() == 0 || res.SizeBytes == 0 {
		t.Errorf("result %+v", res)
	}
	if !strings.Contains(res.Script.String(), "Марина: ") {
		t.Errorf("script labels: %q", res.Script.String()[:80])
	}

	failing := &scriptFakeLLM{name: "writer", reply: func(string) (string, genai.FinishReason, error) {
		return "", genai.FinishReasonStop, errors.New("provider down")
	}}
	_, err = Produce(context.Background(), scriptTestDigest(), NewWriter(failing, nil, renderShow, "Russian", renderLogger()), r,
		EpisodeTags(scriptTestDigest(), "Шоу", nil), filepath.Join(t.TempDir(), "y.mp3"))
	if err == nil || !strings.Contains(err.Error(), "write script") {
		t.Errorf("err = %v", err)
	}
}
