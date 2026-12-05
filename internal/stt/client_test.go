package stt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hackernews-summarizator/internal/audio"
)

const model = "deepdml/faster-whisper-large-v3-turbo-ct2"

func testClient(url string) *Client {
	c := New(url+"/v1/", model, "ru", slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.backoff = time.Millisecond
	return c
}

// A trimmed excerpt of a real speaches verbose_json answer.
const verboseAnswer = `{"task":"transcribe","language":"ru","duration":7.6,
"text":" Всем привет! С вами снова наш подкаст.",
"words":[{"start":0.3,"end":0.86,"word":" Всем","probability":0.98},
{"start":0.86,"end":1.26,"word":" привет!","probability":1.0},
{"start":1.94,"end":2.48,"word":" С","probability":0.99},
{"start":2.48,"end":2.64,"word":" вами","probability":0.99},
{"start":2.64,"end":3.0,"word":" снова","probability":1.0},
{"start":3.0,"end":3.28,"word":" наш","probability":0.99},
{"start":3.28,"end":3.98,"word":" подкаст.","probability":0.99}],
"segments":[{"id":1,"start":0.3,"end":3.98,"text":" Всем привет! С вами снова наш подкаст.","avg_logprob":-0.04,"no_speech_prob":0.0}]}`

func TestTranscribeRequest(t *testing.T) {
	pcm := []int16{0, 1000, -1000, 32767, -32768, 5}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("parse multipart: %v", err)
		}
		for field, want := range map[string]string{
			"model":                     model,
			"language":                  "ru",
			"response_format":           "verbose_json",
			"timestamp_granularities[]": "word",
			"temperature":               "0",
			"prompt":                    "Кубернетис, Постгрес",
		} {
			if got := r.FormValue(field); got != want {
				t.Errorf("field %s = %q, want %q", field, got, want)
			}
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("file part: %v", err)
		}
		defer f.Close()
		if ct := hdr.Header.Get("Content-Type"); ct != "audio/wav" {
			t.Errorf("file content-type %q, want audio/wav", ct)
		}
		if !strings.HasSuffix(hdr.Filename, ".wav") {
			t.Errorf("file name %q, want a .wav name (servers sniff the extension)", hdr.Filename)
		}
		b, _ := io.ReadAll(f)
		got, rate, err := audio.DecodeWAV(b)
		if err != nil {
			t.Fatalf("uploaded file is not a valid WAV: %v", err)
		}
		if rate != 24000 || !slices.Equal(got, pcm) {
			t.Errorf("uploaded %v @ %d, want %v @ 24000", got, rate, pcm)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(verboseAnswer))
	}))
	defer srv.Close()

	tr, err := testClient(srv.URL).Transcribe(context.Background(), pcm, 24000, "Кубернетис, Постгрес")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "Всем привет! С вами снова наш подкаст." {
		t.Errorf("text %q", tr.Text)
	}
	if len(tr.Words) != 7 {
		t.Fatalf("%d words, want 7", len(tr.Words))
	}
	if w := tr.Words[1]; w.Text != "привет!" || w.Start != 0.86 || w.End != 1.26 {
		t.Errorf("word 1 = %+v", w)
	}
}

func TestTranscribeOmitsEmptyPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		if _, ok := r.MultipartForm.Value["prompt"]; ok {
			t.Error("empty prompt must not be sent")
		}
		w.Write([]byte(verboseAnswer))
	}))
	defer srv.Close()
	if _, err := testClient(srv.URL).Transcribe(context.Background(), []int16{1, 2}, 24000, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeWordsFromSegments(t *testing.T) {
	c := testClient("http://unused")
	tr, err := c.decode([]byte(`{"text":"Да, конечно.","segments":[
		{"words":[{"word":" Да,","start":0.1,"end":0.3}]},
		{"words":[{"word":" конечно.","start":0.4,"end":0.9},{"word":"  ","start":0.9,"end":0.9}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Word{{"Да,", 0.1, 0.3}, {"конечно.", 0.4, 0.9}}
	if !slices.Equal(tr.Words, want) {
		t.Errorf("words %+v, want %+v", tr.Words, want)
	}
	if _, err := c.decode([]byte(`<html>502</html>`)); err == nil {
		t.Error("want an error for a non-JSON body")
	}
}

func TestStripHallucination(t *testing.T) {
	words := func(s string) []Word {
		var out []Word
		for i, f := range strings.Fields(s) {
			out = append(out, Word{Text: f, Start: float64(i), End: float64(i) + 0.5})
		}
		return out
	}
	cases := []struct {
		name, text, want string
	}{
		{
			name: "continuation credit",
			text: "Следующая тема касается безопасности, и она, увы, не слишком радостная. Продолжение следует...",
			want: "Следующая тема касается безопасности, и она, увы, не слишком радостная.",
		},
		{
			name: "subtitle author with a name",
			text: "Вот и всё на сегодня. Субтитры создавал DimaTorzok",
			want: "Вот и всё на сегодня.",
		},
		{
			name: "editor credit with several names",
			text: "Ну что ж, до встречи. Редактор субтитров А.Семкин Корректор А.Егорова",
			want: "Ну что ж, до встречи.",
		},
		{
			name: "whole clip is a hallucination",
			text: "Спасибо за просмотр!",
			want: "",
		},
		{
			name: "phrase far from the end is real speech",
			text: "Продолжение следует в каждой серии, говорит автор, и зрители ждут новых выпусков уже который год подряд.",
			want: "Продолжение следует в каждой серии, говорит автор, и зрители ждут новых выпусков уже который год подряд.",
		},
		{
			name: "clean transcript untouched",
			text: "Всем привет! С вами снова наш подкаст.",
			want: "Всем привет! С вами снова наш подкаст.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripHallucination(Transcript{Text: tc.text, Words: words(tc.text)})
			if got.Text != tc.want {
				t.Errorf("text %q, want %q", got.Text, tc.want)
			}
			if wantWords := words(tc.want); !slices.Equal(got.Words, wantWords) {
				t.Errorf("words %v, want %v", got.Words, wantWords)
			}
		})
	}
}

func TestTranscribeRetriesThenFails(t *testing.T) {
	t.Run("transient 502 recovers", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			w.Write([]byte(verboseAnswer))
		}))
		defer srv.Close()
		if _, err := testClient(srv.URL).Transcribe(context.Background(), []int16{1}, 24000, ""); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 2 {
			t.Errorf("%d calls, want 2", calls.Load())
		}
	})

	t.Run("persistent 503 is ErrUnavailable", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, `{"detail":"model loading"}`, http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		_, err := testClient(srv.URL).Transcribe(context.Background(), []int16{1}, 24000, "")
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "model loading") {
			t.Fatalf("err = %v, want ErrUnavailable with the server detail", err)
		}
		if calls.Load() != maxAttempts {
			t.Errorf("%d calls, want %d", calls.Load(), maxAttempts)
		}
	})

	t.Run("4xx not retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte(`{"detail":[{"msg":"field required","loc":["body","model"]}]}`))
		}))
		defer srv.Close()
		_, err := testClient(srv.URL).Transcribe(context.Background(), []int16{1}, 24000, "")
		if err == nil || errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "field required") {
			t.Fatalf("err = %v, want a plain 422 error with the detail", err)
		}
		if calls.Load() != 1 {
			t.Errorf("%d calls, want 1", calls.Load())
		}
	})

	t.Run("server down", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, err := testClient(url).Transcribe(context.Background(), []int16{1}, 24000, "")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestTranscribeRejectsBadInput(t *testing.T) {
	c := testClient("http://127.0.0.1:1")
	if _, err := c.Transcribe(context.Background(), nil, 24000, ""); err == nil {
		t.Error("empty audio: want an error")
	}
	if _, err := c.Transcribe(context.Background(), []int16{1}, 0, ""); err == nil {
		t.Error("zero sample rate: want an error")
	}
}
