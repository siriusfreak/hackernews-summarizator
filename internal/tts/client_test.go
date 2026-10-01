package tts

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hackernews-summarizator/internal/audio"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testClient(url string) *Client {
	c := New(url+"/v1/", "Russian", quietLogger())
	c.backoff = time.Millisecond
	return c
}

// pcmBody returns the exact body the server sends for outTok output tokens.
func pcmBody(outTok int) []byte {
	b := make([]byte, (outTok-1)*bytesPerToken)
	for i := 0; i < len(b)/2; i++ {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(i%2000-1000)))
	}
	return b
}

// speechHandler answers like vLLM-Omni: raw pcm plus token headers.
func speechHandler(outTok, totalTok int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/pcm")
		w.Header().Set("X-VLLM-OMNI-OUTPUT-TOKENS", strconv.Itoa(outTok))
		w.Header().Set("X-VLLM-OMNI-TOTAL-TOKENS", strconv.Itoa(totalTok))
		w.Write(pcmBody(outTok))
	}
}

func TestSpeakRequestAndDecode(t *testing.T) {
	text := "Привет! Сегодня в выпуске мы поговорим о новой версии языка Го."
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" {
			t.Errorf("request %s %s, want POST /v1/audio/speech", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content-type %q", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		speechHandler(126, 168)(w, r)
	}))
	defer srv.Close()

	sp, err := testClient(srv.URL).Speak(context.Background(), text, "vivian")
	if err != nil {
		t.Fatal(err)
	}

	runes := len([]rune(text))
	want := map[string]any{
		"input":           text,
		"voice":           "vivian",
		"language":        "Russian",
		"response_format": "pcm",
		"max_new_tokens":  float64(100 + 2*runes),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("request %s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("request has extra fields (instructions/seed/speed/sample_rate must never be sent): %v", got)
	}

	if sp.OutputTokens != 126 || sp.TotalTokens != 168 || sp.MaxNewTokens != 100+2*runes {
		t.Errorf("tokens out=%d total=%d max=%d", sp.OutputTokens, sp.TotalTokens, sp.MaxNewTokens)
	}
	if len(sp.PCM) != 125*1920 {
		t.Errorf("%d samples, want %d", len(sp.PCM), 125*1920)
	}
	if sp.PCM[0] != -1000 || sp.PCM[1] != -999 {
		t.Errorf("samples not decoded as little-endian s16: %v", sp.PCM[:2])
	}
	if sp.Duration() != 10*time.Second {
		t.Errorf("duration %v, want 10s", sp.Duration())
	}
}

func TestMaxNewTokens(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"Hello.", 112},
		// Cyrillic is 2 bytes per rune: the limit must follow runes.
		{"Привет.", 114},
		{strings.Repeat("я", 400), 900},
		{strings.Repeat("я", 950), 2000},
		{strings.Repeat("я", 5000), 2000},
	}
	for _, tc := range cases {
		if got := MaxNewTokens(tc.text); got != tc.want {
			t.Errorf("MaxNewTokens(%d runes) = %d, want %d", len([]rune(tc.text)), got, tc.want)
		}
	}
}

func TestSpeechTruncated(t *testing.T) {
	cases := []struct {
		name      string
		sp        Speech
		truncated bool
	}{
		{name: "normal", sp: Speech{OutputTokens: 126, TotalTokens: 168, MaxNewTokens: 326}},
		{name: "hit the limit", sp: Speech{OutputTokens: 326, TotalTokens: 368, MaxNewTokens: 326}, truncated: true},
		{name: "context exhausted", sp: Speech{OutputTokens: 1990, TotalTokens: 2040, MaxNewTokens: 2000}, truncated: true},
		// The Russian sidecar sends no token headers: the total is unknown
		// and only the output count can tell.
		{name: "no headers, normal", sp: Speech{OutputTokens: 1990, MaxNewTokens: 2000, Inferred: true}},
		{name: "no headers, hit the limit", sp: Speech{OutputTokens: 2000, MaxNewTokens: 2000, Inferred: true}, truncated: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sp.Truncated(); got != tc.truncated {
				t.Errorf("Truncated() = %v, want %v", got, tc.truncated)
			}
		})
	}
}

// A truncated generation is a normal 200: Speak returns it and the flag says so.
func TestSpeakReportsTruncation(t *testing.T) {
	text := "Короткий текст."
	limit := MaxNewTokens(text)
	srv := httptest.NewServer(speechHandler(limit, limit+20))
	defer srv.Close()

	sp, err := testClient(srv.URL).Speak(context.Background(), text, "vivian")
	if err != nil {
		t.Fatal(err)
	}
	if !sp.Truncated() {
		t.Errorf("out=%d max=%d: want Truncated()", sp.OutputTokens, sp.MaxNewTokens)
	}
}

func TestSpeakInvalidAudio(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "length does not match tokens",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-VLLM-OMNI-OUTPUT-TOKENS", "50")
				w.Write(pcmBody(40))
			},
			wantErr: "does not match",
		},
		{
			name: "empty body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-VLLM-OMNI-OUTPUT-TOKENS", "1")
			},
			wantErr: "empty audio",
		},
		{
			name: "odd length",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-VLLM-OMNI-OUTPUT-TOKENS", "2")
				w.Write(make([]byte, 3841))
			},
			wantErr: "odd pcm length",
		},
		{
			name: "json instead of audio",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"error":{"message":"engine dead","type":"InternalError","code":500}}`))
			},
			wantErr: "engine dead",
		},
		{
			name:    "no header, body cut mid-token",
			handler: sidecarHandler(make([]byte, 3*bytesPerToken+2)),
			wantErr: "not a whole number of tokens",
		},
		{
			name: "garbage token header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-VLLM-OMNI-OUTPUT-TOKENS", "lots")
				w.Write(pcmBody(3))
			},
			wantErr: "bad X-Vllm-Omni-Output-Tokens",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tc.handler(w, r)
			}))
			defer srv.Close()

			_, err := testClient(srv.URL).Speak(context.Background(), "Текст для проверки.", "vivian")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
			}
			// The server answered, so it is up: a malformed body is a
			// per-chunk failure, not an outage.
			if errors.Is(err, ErrUnavailable) {
				t.Errorf("malformed audio must not be reported as ErrUnavailable: %v", err)
			}
			if n := calls.Load(); n != maxAttempts {
				t.Errorf("%d requests, want %d (malformed bodies are retried)", n, maxAttempts)
			}
		})
	}
}

// sidecarHandler answers like the Russian server behind tts-ru-prep: raw pcm
// with only the content headers — no token counts.
func sidecarHandler(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/pcm")
		w.Write(body)
	}
}

// Without the token headers the exact length rule still recovers the count,
// so truncation stays detectable; the total is unknown.
func TestSpeakInfersTokensWithoutHeader(t *testing.T) {
	text := "Текст."
	cases := []struct {
		name      string
		outTok    int
		truncated bool
	}{
		{"normal", 77, false},
		{"at max_new_tokens", MaxNewTokens(text), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(sidecarHandler(pcmBody(tc.outTok)))
			defer srv.Close()

			sp, err := testClient(srv.URL).Speak(context.Background(), text, "albus865")
			if err != nil {
				t.Fatal(err)
			}
			if sp.OutputTokens != tc.outTok || sp.TotalTokens != 0 || !sp.Inferred {
				t.Errorf("out=%d total=%d inferred=%v, want %d, 0 (unknown), true", sp.OutputTokens, sp.TotalTokens, sp.Inferred, tc.outTok)
			}
			if len(sp.PCM) != (tc.outTok-1)*1920 {
				t.Errorf("%d samples, want %d", len(sp.PCM), (tc.outTok-1)*1920)
			}
			if sp.Truncated() != tc.truncated {
				t.Errorf("Truncated() = %v, want %v", sp.Truncated(), tc.truncated)
			}
		})
	}
}

// With the header present the body must match it exactly, as before.
func TestSpeakHeaderStaysStrict(t *testing.T) {
	srv := httptest.NewServer(speechHandler(30, 60))
	defer srv.Close()
	sp, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "vivian")
	if err != nil {
		t.Fatal(err)
	}
	if sp.Inferred || sp.OutputTokens != 30 || sp.TotalTokens != 60 {
		t.Errorf("out=%d total=%d inferred=%v, want 30, 60, false", sp.OutputTokens, sp.TotalTokens, sp.Inferred)
	}
}

// testWAV is a 24 kHz mono 16-bit WAV of the given length.
func testWAV(d time.Duration) []byte {
	pcm := make([]int16, int(d.Seconds()*SampleRate))
	for i := range pcm {
		pcm[i] = int16(i%200 - 100)
	}
	return audio.EncodeWAV(pcm, SampleRate)
}

func TestSpeakAsReference(t *testing.T) {
	wav := testWAV(8 * time.Second)
	ref, err := NewReference(wav, "  Но кто ж она, твоя прекрасная подруга?\n")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Text() != "Но кто ж она, твоя прекрасная подруга?" || ref.Duration() != 8*time.Second {
		t.Errorf("reference text %q, duration %v", ref.Text(), ref.Duration())
	}

	var bodies []map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, got)
		mu.Unlock()
		sidecarHandler(pcmBody(40))(w, r)
	}))
	defer srv.Close()

	c := testClient(srv.URL)
	// The label never reaches the server: a name next to ref_audio would
	// select a different voice or be refused.
	voice := Voice{Name: "ref:ruls-2826", Ref: ref}
	text := "Олег на месте."
	for range 2 {
		sp, err := c.SpeakAs(context.Background(), text, voice)
		if err != nil {
			t.Fatal(err)
		}
		if sp.OutputTokens != 40 || !sp.Inferred {
			t.Errorf("out=%d inferred=%v", sp.OutputTokens, sp.Inferred)
		}
	}

	wantURL := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wav)
	want := map[string]any{
		"input":           text,
		"ref_audio":       wantURL,
		"ref_text":        "Но кто ж она, твоя прекрасная подруга?",
		"language":        "Russian",
		"response_format": "pcm",
		"max_new_tokens":  float64(MaxNewTokens(text)),
	}
	for i, got := range bodies {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("request %d: %s = %.80v, want %.80v", i, k, got[k], v)
			}
		}
		if len(got) != len(want) {
			t.Errorf("request %d has extra fields (voice must not travel with ref_audio): %v", i, slices.Sorted(maps.Keys(got)))
		}
	}
	// The server caches the decoded reference by the exact data URL string.
	if len(bodies) != 2 || bodies[0]["ref_audio"] != bodies[1]["ref_audio"] || ref.DataURL() != wantURL {
		t.Error("the reference must be sent as the identical data URL every time")
	}
}

func TestNewReferenceRejects(t *testing.T) {
	cases := []struct {
		name    string
		wav     []byte
		text    string
		wantErr string
	}{
		{"not a wav", []byte("ID3 an mp3 really"), "текст", "RIFF"},
		{"no transcript", testWAV(5 * time.Second), "  \n", "empty transcript"},
		{"too short", testWAV(500 * time.Millisecond), "текст", "want 1s–30s"},
		{"too long", testWAV(31 * time.Second), "текст", "want 1s–30s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewReference(tc.wav, tc.text)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestVoiceString(t *testing.T) {
	ref, err := NewReference(testWAV(2*time.Second), "текст")
	if err != nil {
		t.Fatal(err)
	}
	v := Voice{Name: "ref:x", Ref: ref}
	if s := fmt.Sprint(v); s != "ref:x" {
		t.Errorf("a reference voice prints as %.80q: the data URL would flood every log line", s)
	}
	if s := fmt.Sprint(ServerVoice("albus865")); s != "albus865" {
		t.Errorf("server voice prints as %q", s)
	}
}

// The Russian server reports a generation that ran out of tokens as a 500
// with no audio. That is this take's failure, not an outage: no retry, no
// ErrUnavailable, and the counts tell the context from max_new_tokens.
func TestSpeakTruncatedError(t *testing.T) {
	cases := []struct {
		name        string
		gen, budget int
		contextFull bool
	}{
		{"max_new_tokens", 120, 120, false},
		{"context", 1934, 4096, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"error": {"message": "Qwen3-TTS Base did not emit codec EOS before its token budget (%d/%d codec tokens); the generated audio is incomplete.", "type": "server_error", "param": null, "code": 500}}`, tc.gen, tc.budget)
			}))
			defer srv.Close()

			_, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "albus865")
			var te *TruncatedError
			if !errors.As(err, &te) {
				t.Fatalf("err = %v, want *TruncatedError", err)
			}
			if te.Generated != tc.gen || te.Budget != tc.budget || te.ContextFull() != tc.contextFull {
				t.Errorf("truncated %d/%d context=%v, want %d/%d %v", te.Generated, te.Budget, te.ContextFull(), tc.gen, tc.budget, tc.contextFull)
			}
			if errors.Is(err, ErrUnavailable) {
				t.Error("running out of tokens is not an outage")
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d requests, want 1 (not retried by the client)", n)
			}
		})
	}
}

func TestSpeakClientErrorNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"Unsupported language: ru. Supported: Russian, English","type":"BadRequestError","param":null,"code":400}}`))
	}))
	defer srv.Close()

	_, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "vivian")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != 400 || apiErr.Type != "BadRequestError" || !strings.Contains(apiErr.Message, "Unsupported language") {
		t.Errorf("api error %+v", apiErr)
	}
	if !strings.Contains(err.Error(), "Unsupported language: ru") {
		t.Errorf("error text %q lacks the server message", err)
	}
	if errors.Is(err, ErrUnavailable) {
		t.Error("a 400 is our bug, not an outage")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d requests, want 1 (4xx is not retried)", n)
	}
}

func TestSpeakRetriesTransientErrors(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					http.Error(w, "busy", status)
					return
				}
				speechHandler(30, 60)(w, r)
			}))
			defer srv.Close()

			sp, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "vivian")
			if err != nil {
				t.Fatal(err)
			}
			if sp.OutputTokens != 30 || calls.Load() != 2 {
				t.Errorf("out=%d after %d calls, want 30 after 2", sp.OutputTokens, calls.Load())
			}
		})
	}
}

func TestSpeakUnavailable(t *testing.T) {
	t.Run("persistent 503", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"message":"model is loading","type":"ServiceUnavailable","code":503}}`))
		}))
		defer srv.Close()

		_, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "vivian")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if !strings.Contains(err.Error(), "model is loading") {
			t.Errorf("error %q lacks the server message", err)
		}
		if n := calls.Load(); n != maxAttempts {
			t.Errorf("%d requests, want %d", n, maxAttempts)
		}
	})

	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, err := testClient(url).Speak(context.Background(), "Текст.", "vivian")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("request timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Draining the body lets the server notice the client hanging up.
			io.Copy(io.Discard, r.Body)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)

		c := testClient(srv.URL)
		c.timeout = 20 * time.Millisecond
		_, err := c.Speak(context.Background(), "Текст.", "vivian")
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want ErrUnavailable wrapping the deadline", err)
		}
	})
}

// Our own shutdown is not an outage and must not be retried.
func TestSpeakCancelled(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	_, err := testClient(srv.URL).Speak(ctx, "Текст.", "vivian")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want context.Canceled and not ErrUnavailable", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d requests after cancel, want 1", n)
	}
}

func TestSpeakRejectsBadInputLocally(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	c := testClient(srv.URL)

	if _, err := c.Speak(context.Background(), "  \n", "vivian"); err == nil {
		t.Error("empty input: want an error")
	}
	if _, err := c.Speak(context.Background(), "Текст.", ""); err == nil {
		t.Error("no voice: want an error")
	}
	if _, err := c.SpeakAs(context.Background(), "Текст.", Voice{}); err == nil {
		t.Error("zero voice: want an error")
	}
	if calls.Load() != 0 {
		t.Error("invalid input must not reach the server")
	}
}

func TestRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{"": 0, "x": 0, "-1": 0, "2": 2 * time.Second, "600": maxRetryAfter}
	for v, want := range cases {
		h := http.Header{}
		h.Set("Retry-After", v)
		if got := retryAfter(h); got != want {
			t.Errorf("Retry-After %q: %v, want %v", v, got, want)
		}
	}
}

func TestVoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/audio/voices" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"voices":["aiden","vivian"],"uploaded_voices":["clone1",{"name":"clone2"}]}`))
	}))
	defer srv.Close()

	got, err := testClient(srv.URL).Voices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aiden", "vivian", "clone1", "clone2"}; !slices.Equal(got, want) {
		t.Errorf("voices %v, want %v", got, want)
	}
}

func TestVoicesUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream connect error", http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := testClient(srv.URL).Voices(context.Background())
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "upstream connect error") {
		t.Fatalf("err = %v, want ErrUnavailable with the body", err)
	}
}
