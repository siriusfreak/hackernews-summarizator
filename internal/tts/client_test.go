package tts

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

func TestSpeechFlags(t *testing.T) {
	cases := []struct {
		name      string
		sp        Speech
		runes     int
		truncated bool
		runaway   bool
	}{
		{name: "normal", sp: Speech{OutputTokens: 126, TotalTokens: 168, MaxNewTokens: 326}, runes: 116},
		{name: "hit the limit", sp: Speech{OutputTokens: 326, TotalTokens: 368, MaxNewTokens: 326}, runes: 116, truncated: true, runaway: true},
		{name: "context exhausted", sp: Speech{OutputTokens: 1990, TotalTokens: 2040, MaxNewTokens: 2000}, runes: 1200, truncated: true},
		{name: "runaway boundary not flagged", sp: Speech{OutputTokens: 210, MaxNewTokens: 400}, runes: 100},
		{name: "runaway", sp: Speech{OutputTokens: 211, MaxNewTokens: 400}, runes: 100, runaway: true},
		{name: "drawled interjection", sp: Speech{OutputTokens: 55, MaxNewTokens: 108}, runes: 4, runaway: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sp.Truncated(); got != tc.truncated {
				t.Errorf("Truncated() = %v, want %v", got, tc.truncated)
			}
			if got := tc.sp.Runaway(tc.runes); got != tc.runaway {
				t.Errorf("Runaway(%d) = %v, want %v", tc.runes, got, tc.runaway)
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

// Without the token header the exact length rule still recovers the count, so
// truncation stays detectable.
func TestSpeakInfersTokensWithoutHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(pcmBody(77))
	}))
	defer srv.Close()

	sp, err := testClient(srv.URL).Speak(context.Background(), "Текст.", "aiden")
	if err != nil {
		t.Fatal(err)
	}
	if sp.OutputTokens != 77 || sp.TotalTokens != 0 {
		t.Errorf("out=%d total=%d, want 77 and 0", sp.OutputTokens, sp.TotalTokens)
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
