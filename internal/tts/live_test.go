package tts_test

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/stt"
	"hackernews-summarizator/internal/tts"
)

// TestLiveMediaChain runs one sentence through the real services: synthesize
// → trim → level → transcribe → encode. It talks to the shared GPU, so it only
// runs with PODCAST_LIVE=1:
//
//	PODCAST_LIVE=1 go test -run TestLiveMediaChain -v ./internal/tts/
//
// It speaks with the Russian model's preset voice by default.
// PODCAST_LIVE_TTS_URL / PODCAST_LIVE_WHISPER_URL override the LAN endpoints
// and PODCAST_LIVE_VOICE the voice (vivian for the German model at
// https://tts.i.siriusfrk.me/v1); PODCAST_LIVE_OUT keeps the MP3 in that
// directory for listening.
func TestLiveMediaChain(t *testing.T) {
	if os.Getenv("PODCAST_LIVE") != "1" {
		t.Skip("live TTS/whisper test; set PODCAST_LIVE=1")
	}
	ttsURL := envOr("PODCAST_LIVE_TTS_URL", "https://tts-ru.i.siriusfrk.me/v1")
	whisperURL := envOr("PODCAST_LIVE_WHISPER_URL", "https://whisper.i.siriusfrk.me/v1")
	voice := envOr("PODCAST_LIVE_VOICE", "albus865")
	const text = "Сегодня в выпуске мы поговорим о новой версии языка Го и о том, почему разработчики так ждали этот релиз."
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := tts.New(ttsURL, "Russian", nil)
	voices, err := client.Voices(ctx)
	if err != nil {
		t.Fatalf("voices: %v", err)
	}
	if !slices.Contains(voices, voice) {
		t.Fatalf("voice %q not offered: %v", voice, voices)
	}

	start := time.Now()
	sp, err := client.Speak(ctx, text, voice)
	if err != nil {
		t.Fatalf("speak: %v", err)
	}
	runes := utf8.RuneCountInString(text)
	t.Logf("tts: %d runes, out_tokens=%d (inferred %v) total_tokens=%d max_new_tokens=%d, raw %v, latency %v, truncated=%v",
		runes, sp.OutputTokens, sp.Inferred, sp.TotalTokens, sp.MaxNewTokens, sp.Duration(),
		time.Since(start).Round(time.Millisecond), sp.Truncated())
	// Both models' runaway bounds are at least 25 + 1.3·runes.
	if sp.Truncated() || float64(sp.OutputTokens) > 25+1.3*float64(runes) {
		t.Errorf("a plain sentence came back truncated/runaway")
	}
	if want := (sp.OutputTokens - 1) * 1920; len(sp.PCM) != want {
		t.Errorf("%d samples, want (out_tokens-1)*1920 = %d", len(sp.PCM), want)
	}

	trimmed := audio.TrimSilence(sp.PCM, tts.SampleRate)
	trimDur := audio.Duration(len(trimmed), tts.SampleRate)
	gap := audio.LongestSilence(trimmed, tts.SampleRate)
	rate := float64(runes) / trimDur.Seconds()
	t.Logf("trim: %v → %v (cut %v), longest internal silence %v, speech rate %.1f runes/s",
		sp.Duration(), trimDur, sp.Duration()-trimDur, gap, rate)
	if len(trimmed) == 0 || len(trimmed) >= len(sp.PCM) {
		t.Errorf("trim did not cut anything: %d → %d samples", len(sp.PCM), len(trimmed))
	}
	if gap > 2*time.Second || rate < 9 || rate > 21 {
		t.Errorf("renderer would reject this chunk: gap %v, rate %.1f", gap, rate)
	}

	leveled := audio.Level(trimmed, audio.LevelTargetDBFS, audio.LevelPeakCeilingDBFS)
	t.Logf("level: rms %.1f → %.1f dBFS, peak %.1f → %.1f dBFS",
		rmsDBFS(trimmed), rmsDBFS(leveled), peakDBFS(trimmed), peakDBFS(leveled))
	if peakDBFS(leveled) > audio.LevelPeakCeilingDBFS+0.01 {
		t.Errorf("peak %.2f dBFS above the ceiling", peakDBFS(leveled))
	}

	whisper := stt.New(whisperURL, "deepdml/faster-whisper-large-v3-turbo-ct2", "ru", nil)
	start = time.Now()
	tr, err := whisper.Transcribe(ctx, trimmed, tts.SampleRate, "")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	t.Logf("stt (%v): %q, %d words", time.Since(start).Round(time.Millisecond), tr.Text, len(tr.Words))
	if len(tr.Words) == 0 {
		t.Fatal("no words recognised")
	}
	first, last := tr.Words[0], tr.Words[len(tr.Words)-1]
	t.Logf("stt: first word %q at %.2fs, last word %q ends %.2fs before the clip end",
		first.Text, first.Start, last.Text, trimDur.Seconds()-last.End)
	if r := recall(text, tr.Words); r < 0.75 {
		t.Errorf("content-word recall %.2f < 0.75", r)
	} else {
		t.Logf("stt: content-word recall %.2f", r)
	}

	outDir := os.Getenv("PODCAST_LIVE_OUT")
	if outDir == "" {
		outDir = t.TempDir()
	}
	dst := filepath.Join(outDir, "live-chain.mp3")
	start = time.Now()
	if err := audio.EncodeMP3(ctx, slices.Concat(audio.Silence(tts.SampleRate, 300), leveled), tts.SampleRate,
		audio.Tags{Title: "Проверка", Artist: "Дайджест Хакер Ньюс", Date: time.Now().Format("2006-01-02")}, dst); err != nil {
		t.Fatalf("encode: %v", err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,sample_rate,channels:format=duration",
		"-of", "compact=p=0:nk=1", dst).Output()
	t.Logf("mp3: %s, %d bytes, encoded in %v, ffprobe: %s",
		dst, st.Size(), time.Since(start).Round(time.Millisecond), strings.Join(strings.Fields(string(probe)), " "))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func rmsDBFS(s []int16) float64 {
	var sum float64
	for _, v := range s {
		sum += float64(v) * float64(v)
	}
	return 20 * math.Log10(math.Sqrt(sum/float64(max(len(s), 1)))/32768+1e-12)
}

func peakDBFS(s []int16) float64 {
	p := 0.0
	for _, v := range s {
		p = max(p, math.Abs(float64(v)))
	}
	return 20 * math.Log10(p/32768+1e-12)
}

// recall is a rough version of the renderer's QA metric: the share of input
// words of 4+ letters that whisper heard (matching on the first 5 letters).
func recall(text string, words []stt.Word) float64 {
	norm := func(s string) string {
		s = strings.ToLower(strings.Trim(s, ".,!?;:«»—-… "))
		return strings.ReplaceAll(s, "ё", "е")
	}
	prefix := func(s string) string {
		r := []rune(s)
		return string(r[:min(5, len(r))])
	}
	heard := map[string]bool{}
	for _, w := range words {
		heard[prefix(norm(w.Text))] = true
	}
	total, hit := 0, 0
	for _, f := range strings.Fields(text) {
		w := norm(f)
		if utf8.RuneCountInString(w) < 4 {
			continue
		}
		total++
		if heard[prefix(w)] {
			hit++
		}
	}
	if total == 0 {
		return 1
	}
	return float64(hit) / float64(total)
}
