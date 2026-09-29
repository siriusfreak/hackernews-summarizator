// Package tts is the transport client for the in-cluster Qwen3-TTS server
// (vLLM-Omni, OpenAI-compatible /audio/speech).
//
// It only moves bytes and reports what the server did — tokens used, whether
// the generation hit its limit. Deciding whether a render is good enough
// (retrying drawn-out or mumbled chunks, whisper checks) is the renderer's
// policy, because it needs the text, the trimmed audio and the transcript.
package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SampleRate is the native rate of Qwen3-TTS 12Hz (verified: the WAV header
// says 24000 Hz and pcm bodies are exactly 1920 samples per token).
const SampleRate = 24000

// ErrUnavailable marks failures worth retrying later as a whole job
// (connection refused, timeouts, 5xx, 429): the TTS pod may be cold-starting
// (~6 min) or rebooting, which no per-chunk retry would outlast.
var ErrUnavailable = errors.New("tts unavailable")

const (
	// bytesPerToken: the codec runs at 12.5 tokens per second of audio, i.e.
	// 80 ms = 1920 samples = 3840 bytes per token; the terminal token is not
	// rendered. Held on 100% of 500+ measured responses.
	bytesPerToken = 3840

	// maxTotalTokens: max_model_len is 2048; a total this close to it means
	// the context, not the model, ended the generation.
	maxTotalTokens = 2030

	// requestTimeout: single-request latency is ~21% of the audio length (p90
	// 5.8 s, max 7.4 s at concurrency 4); the slack covers a busy shared GPU.
	requestTimeout = 120 * time.Second

	// maxAttempts bounds transport retries. They only ride out a blip: a pod
	// restart takes minutes, and that case is reported as ErrUnavailable for
	// the worker to retry the whole job later.
	maxAttempts = 3

	// maxRetryAfter caps how long a 429's Retry-After may stall one chunk.
	maxRetryAfter = 30 * time.Second
)

// Client talks to one TTS server. It is safe for concurrent use; limiting
// concurrency (4 requests at most on the shared GPU) is the caller's job.
type Client struct {
	baseURL     string
	language    string
	http        *http.Client
	logger      *slog.Logger
	maxAttempts int
	backoff     time.Duration // first retry delay; doubles per attempt
	timeout     time.Duration // per request
}

// New builds a client. baseURL looks like
// "http://qwen3-tts.qwen3-tts.svc.cluster.local:8000/v1" (a trailing slash is
// fine); language is the English name the server expects ("Russian" — the ISO
// code "ru" is rejected with 400).
func New(baseURL, language string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		baseURL:     strings.TrimRight(baseURL, "/"),
		language:    language,
		http:        &http.Client{}, // per-request timeouts come from the context
		logger:      logger,
		maxAttempts: maxAttempts,
		backoff:     time.Second,
		timeout:     requestTimeout,
	}
}

// Speech is one synthesized chunk and the token accounting behind it.
type Speech struct {
	PCM          []int16 // mono s16 at SampleRate
	OutputTokens int     // X-VLLM-OMNI-OUTPUT-TOKENS
	TotalTokens  int     // X-VLLM-OMNI-TOTAL-TOKENS (input + output); 0 if absent
	MaxNewTokens int     // the limit this request was sent with
}

// Truncated reports that the generation hit a limit and the audio is cut off.
// The server still answers 200 with no other signal, so the token count is the
// only way to tell.
func (s Speech) Truncated() bool {
	return (s.MaxNewTokens > 0 && s.OutputTokens >= s.MaxNewTokens) || s.TotalTokens >= maxTotalTokens
}

// Runaway reports a generation far longer than the text warrants — drawn-out
// vowels, babble, long stalls. Grid-searched over 523 labelled requests: 0.6%
// false positives, 11 of 14 bad outputs caught; the misses are short "Да/Хм"
// drawls under 35 tokens.
func (s Speech) Runaway(runes int) bool {
	return float64(s.OutputTokens) > 30+1.8*float64(runes)
}

// Duration is the playing time of the untrimmed audio.
func (s Speech) Duration() time.Duration {
	return time.Duration(len(s.PCM)) * time.Second / SampleRate
}

// MaxNewTokens is the generation limit for text: min(2000, 100 + 2*runes).
// Real Russian speech used at most 69% of it (median 33%), so it never cuts
// legitimate audio but stops a runaway early. It counts runes, not bytes:
// Cyrillic is two bytes per rune, and len() would let a runaway run twice as
// long before it is cut.
func MaxNewTokens(text string) int {
	return min(2000, 100+2*utf8.RuneCountInString(text))
}

type speechRequest struct {
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	Language       string `json:"language"`
	ResponseFormat string `json:"response_format"`
	MaxNewTokens   int    `json:"max_new_tokens"`
	// Never sent: instructions (400 on this model), seed, sample_rate (only
	// 8000/24000; ffmpeg resamples once at the end), speed (a post-hoc
	// time-stretch that raised whisper CER from ~1% to 3–4%).
}

// APIError is a non-200 answer. The server sends OpenAI-style
// {"error":{"message","type","code"}} bodies; Message carries that message or,
// failing that, the start of the raw body.
type APIError struct {
	StatusCode int
	Type       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Type != "" {
		return fmt.Sprintf("tts returned %d (%s): %s", e.StatusCode, e.Type, e.Message)
	}
	return fmt.Sprintf("tts returned %d: %s", e.StatusCode, e.Message)
}

// Speak synthesizes ONE short chunk (a few sentences, ≤ ~600 runes).
//
// It asks for raw pcm — no container to parse — and validates the body
// against the token header, which catches truncated transfers. Network
// errors, timeouts, 5xx and 429 are retried with backoff and, if they persist,
// returned wrapping ErrUnavailable. Other 4xx mean the request itself is wrong
// and are returned at once as *APIError. A Truncated or Runaway result is NOT
// an error: the caller decides what to do with it.
func (c *Client) Speak(ctx context.Context, text, voice string) (Speech, error) {
	if strings.TrimSpace(text) == "" {
		return Speech{}, errors.New("tts: empty input")
	}
	if voice == "" {
		return Speech{}, errors.New("tts: no voice given")
	}
	limit := MaxNewTokens(text)
	body, err := json.Marshal(speechRequest{
		Input:          text,
		Voice:          voice,
		Language:       c.language,
		ResponseFormat: "pcm",
		MaxNewTokens:   limit,
	})
	if err != nil {
		return Speech{}, fmt.Errorf("tts: encode request: %w", err)
	}

	var lastErr error
	for attempt := 1; ; attempt++ {
		start := time.Now()
		sp, wait, retry, err := c.speakOnce(ctx, body, limit)
		if err == nil {
			c.logger.Debug("tts: synthesized", "voice", voice, "runes", utf8.RuneCountInString(text),
				"out_tokens", sp.OutputTokens, "max_new_tokens", limit, "audio", sp.Duration(),
				"elapsed", time.Since(start).Round(time.Millisecond), "attempt", attempt)
			return sp, nil
		}
		if ctx.Err() != nil {
			return Speech{}, fmt.Errorf("tts: %w", ctx.Err())
		}
		lastErr = err
		if !retry || attempt >= c.maxAttempts {
			break
		}
		if wait == 0 {
			wait = c.backoff << (attempt - 1)
			wait += rand.N(wait/2 + 1) // de-synchronise the concurrent workers
		}
		c.logger.Warn("tts: request failed, retrying", "voice", voice, "attempt", attempt, "wait", wait, "err", err)
		select {
		case <-ctx.Done():
			return Speech{}, fmt.Errorf("tts: %w", ctx.Err())
		case <-time.After(wait):
		}
	}
	return Speech{}, lastErr
}

// speakOnce performs one request. wait is a server-requested delay (429
// Retry-After) or 0; retry says whether another attempt may help.
func (c *Client) speakOnce(ctx context.Context, body []byte, limit int) (sp Speech, wait time.Duration, retry bool, err error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.baseURL+"/audio/speech", bytes.NewReader(body))
	if err != nil {
		return Speech{}, 0, false, fmt.Errorf("tts: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return Speech{}, 0, true, fmt.Errorf("tts request: %w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		// The connection dropped mid-body: the server or the network is flaky.
		return Speech{}, 0, true, fmt.Errorf("tts read response: %w: %w", ErrUnavailable, err)
	}

	if resp.StatusCode != http.StatusOK {
		apiErr := parseAPIError(resp.StatusCode, data)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return Speech{}, retryAfter(resp.Header), true, fmt.Errorf("%w: %w", ErrUnavailable, apiErr)
		}
		return Speech{}, 0, false, apiErr
	}

	sp, err = decodeSpeech(resp.Header, data, limit)
	if err != nil {
		// The service answered, so it is up; a fresh generation usually
		// comes back well-formed.
		return Speech{}, 0, true, err
	}
	return sp, 0, false, nil
}

// decodeSpeech validates a 200 pcm body against the token headers.
func decodeSpeech(h http.Header, data []byte, limit int) (Speech, error) {
	if ct := h.Get("Content-Type"); strings.HasPrefix(ct, "application/json") {
		return Speech{}, fmt.Errorf("tts: got JSON instead of audio: %w", parseAPIError(http.StatusOK, data))
	}
	if len(data) == 0 {
		return Speech{}, errors.New("tts: empty audio (the model stopped at once)")
	}
	if len(data)%2 != 0 {
		return Speech{}, fmt.Errorf("tts: odd pcm length %d", len(data))
	}

	outTok, err := headerInt(h, "X-Vllm-Omni-Output-Tokens")
	if err != nil {
		return Speech{}, err
	}
	totalTok, err := headerInt(h, "X-Vllm-Omni-Total-Tokens")
	if err != nil {
		return Speech{}, err
	}
	if outTok < 0 {
		// Without the header there is nothing to validate against, but the
		// length→tokens relation is exact, so truncation stays detectable.
		if len(data)%bytesPerToken != 0 {
			return Speech{}, fmt.Errorf("tts: pcm length %d is not a whole number of tokens", len(data))
		}
		outTok = len(data)/bytesPerToken + 1
	} else if want := (outTok - 1) * bytesPerToken; len(data) != want {
		return Speech{}, fmt.Errorf("tts: pcm length %d does not match %d output tokens (want %d bytes)", len(data), outTok, want)
	}

	pcm := make([]int16, len(data)/2)
	for i := range pcm {
		pcm[i] = int16(uint16(data[2*i]) | uint16(data[2*i+1])<<8)
	}
	return Speech{PCM: pcm, OutputTokens: outTok, TotalTokens: max(totalTok, 0), MaxNewTokens: limit}, nil
}

// headerInt returns -1 when the header is absent.
func headerInt(h http.Header, name string) (int, error) {
	v := strings.TrimSpace(h.Get(name))
	if v == "" {
		return -1, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("tts: bad %s header %q", name, v)
	}
	return n, nil
}

func parseAPIError(status int, body []byte) *APIError {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return &APIError{StatusCode: status, Type: e.Error.Type, Message: e.Error.Message}
	}
	msg := strings.TrimSpace(string(body))
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &APIError{StatusCode: status, Message: msg}
}

func retryAfter(h http.Header) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || secs <= 0 {
		return 0
	}
	return min(time.Duration(secs)*time.Second, maxRetryAfter)
}

// Voices lists the voices the server offers (GET /audio/voices). It is cheap,
// so it doubles as a health check; a failure to reach the server wraps
// ErrUnavailable.
func (c *Client) Voices(ctx context.Context) ([]string, error) {
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodGet, c.baseURL+"/audio/voices", nil)
	if err != nil {
		return nil, fmt.Errorf("tts voices: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("tts voices: %w", ctx.Err())
		}
		return nil, fmt.Errorf("tts voices: %w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("tts voices: read: %w: %w", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := parseAPIError(resp.StatusCode, data)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return nil, fmt.Errorf("tts voices: %w: %w", ErrUnavailable, apiErr)
		}
		return nil, fmt.Errorf("tts voices: %w", apiErr)
	}

	// {"voices":["aiden",...],"uploaded_voices":[...]} — uploaded (cloned)
	// voices are usable too; they may be names or objects with a name.
	var out struct {
		Voices   []string          `json:"voices"`
		Uploaded []json.RawMessage `json:"uploaded_voices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("tts voices: decode: %w", err)
	}
	voices := out.Voices
	for _, raw := range out.Uploaded {
		var name string
		if json.Unmarshal(raw, &name) == nil && name != "" {
			voices = append(voices, name)
			continue
		}
		var obj struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &obj) == nil && obj.Name != "" {
			voices = append(voices, obj.Name)
		}
	}
	return voices, nil
}
