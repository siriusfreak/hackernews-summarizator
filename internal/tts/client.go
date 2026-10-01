// Package tts is the transport client for the in-cluster Qwen3-TTS servers
// (vLLM-Omni, OpenAI-compatible /audio/speech). Two are in use, behind the
// same API:
//
//   - the native Russian model (Qwen3-TTS 12Hz 1.7B Base + ru-stress LoRA,
//     stack qwen3-tts-ru), reached through its tts-ru-prep sidecar. The
//     sidecar puts RUAccent stress marks into the text, forces the language
//     to Russian and fills in its preset voice; any other voice is cloned per
//     request from a reference recording (Voice.Ref). It passes back only the
//     content headers, so the token count comes from the body length, and the
//     model reports a generation that ran out of tokens as HTTP 500
//     (*TruncatedError) rather than as a short 200;
//   - the German-tuned 0.6B CustomVoice model (stack qwen3-tts) with its
//     built-in speakers, which sends X-VLLM-OMNI-*-TOKENS headers and answers
//     a cut-off generation with a 200.
//
// The client only moves bytes and reports what the server did — tokens used,
// whether the generation hit its limit. Deciding whether a take is good
// enough (runaway generations, drawn-out or mumbled chunks, whisper checks)
// is the renderer's policy: it needs the text, the trimmed audio, the
// transcript and the model's measured behaviour.
package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"hackernews-summarizator/internal/audio"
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
	// rendered. Held on 100% of 500+ responses of the German model and on
	// 1746 of 1746 of the Russian one.
	bytesPerToken = 3840

	// maxTotalTokens: max_model_len is 2048; a total this close to it means
	// the context, not the model, ended the generation. Only the German
	// server reports the total.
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

	// The Russian server's limits on a reference recording (tts-ru-prep).
	minReferenceAudio = time.Second
	maxReferenceAudio = 30 * time.Second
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
// "http://qwen3-tts-ru.qwen3-tts-ru.svc.cluster.local:8000/v1" (a trailing
// slash is fine); language is the English name the server expects ("Russian"
// — the ISO code "ru" is rejected with 400 by the German server; the Russian
// one accepts either and forces Russian anyway).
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

// Voice is who speaks a request: a voice the server offers, sent by name, or
// a reference recording the model clones per request (ICL: the recording and
// its exact transcript go as "ref_audio" and "ref_text"). The two are never
// sent together.
type Voice struct {
	// Name is the server's voice id ("albus865", "vivian"). For a reference
	// voice it is only a label for logs and errors ("ref:ruls-2826") and is
	// not sent.
	Name string
	// Ref, when set, is the recording to clone.
	Ref *Reference
}

// ServerVoice is a voice the server offers under name.
func ServerVoice(name string) Voice { return Voice{Name: name} }

// String is the voice's label; it keeps a reference's half a megabyte of
// base64 out of log lines.
func (v Voice) String() string { return v.Name }

// Reference is a recording to clone a voice from. Build it with NewReference.
type Reference struct {
	text     string
	dataURL  string
	duration time.Duration
}

// NewReference prepares a reference recording: wav is a 16-bit PCM WAV file
// of clean speech, 1–30 s long (the Russian server's limits), and text is its
// exact transcript — the model was fine-tuned on cloning with a transcript
// only, and the server refuses a reference without one (x-vector mode).
//
// The data URL is built here, once: the server caches the decoded reference
// keyed by that exact string (an LRU of 1024 entries), so every request must
// carry identical bytes. 8.3 s at 24 kHz is ~533 KB of base64 per request.
func NewReference(wav []byte, text string) (*Reference, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("tts reference: empty transcript")
	}
	pcm, rate, err := audio.DecodeWAV(wav)
	if err != nil {
		return nil, fmt.Errorf("tts reference: %w", err)
	}
	dur := audio.Duration(len(pcm), rate)
	if dur < minReferenceAudio || dur > maxReferenceAudio {
		return nil, fmt.Errorf("tts reference: %v of audio, want %v–%v", dur.Round(10*time.Millisecond), minReferenceAudio, maxReferenceAudio)
	}
	return &Reference{
		text:     text,
		dataURL:  "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wav),
		duration: dur,
	}, nil
}

// Text is the recording's transcript.
func (r *Reference) Text() string { return r.text }

// Duration is the recording's length.
func (r *Reference) Duration() time.Duration { return r.duration }

// DataURL is the recording as sent in "ref_audio".
func (r *Reference) DataURL() string { return r.dataURL }

// Speech is one synthesized chunk and the token accounting behind it.
type Speech struct {
	PCM []int16 // mono s16 at SampleRate
	// OutputTokens is X-VLLM-OMNI-OUTPUT-TOKENS or, when the server does not
	// send it (the Russian sidecar), len(body)/3840 + 1: the relation is
	// exact, the terminal token being silent.
	OutputTokens int
	// TotalTokens is X-VLLM-OMNI-TOTAL-TOKENS (prompt + output); 0 means
	// unknown — the header was absent.
	TotalTokens  int
	MaxNewTokens int // the limit this request was sent with
	// Inferred: OutputTokens was derived from the body length because the
	// server sent no token header.
	Inferred bool
}

// Truncated reports that the generation hit a limit and the audio is cut off.
// The German server answers such a generation with a 200 and no other signal,
// so the token counts are the only way to tell: OutputTokens at
// max_new_tokens, or a total at the 2048-token context. Without the headers
// the total is unknown and only the first rule applies. The Russian server
// reports both limits as a 500 instead (*TruncatedError); a 200 of it at the
// budget is complete in fact (the end token was the last one allowed), but at
// 100+2·runes tokens such a take is far past any runaway bound anyway.
func (s Speech) Truncated() bool {
	return (s.MaxNewTokens > 0 && s.OutputTokens >= s.MaxNewTokens) || (s.TotalTokens > 0 && s.TotalTokens >= maxTotalTokens)
}

// Duration is the playing time of the untrimmed audio.
func (s Speech) Duration() time.Duration {
	return time.Duration(len(s.PCM)) * time.Second / SampleRate
}

// MaxNewTokens is the generation limit for text: min(2000, 100 + 2*runes).
// Real Russian speech used at most 69% of it on the German model (median
// 33%) and at most 42% on the Russian one (p99 39%), so it never cuts
// legitimate audio but stops a runaway early. It counts runes, not bytes:
// Cyrillic is two bytes per rune, and len() would let a runaway run twice as
// long before it is cut.
func MaxNewTokens(text string) int {
	return min(2000, 100+2*utf8.RuneCountInString(text))
}

type speechRequest struct {
	Input string `json:"input"`
	// Voice, or RefAudio and RefText: never both. The Russian sidecar fills
	// in its preset voice only when neither is sent.
	Voice          string `json:"voice,omitempty"`
	RefAudio       string `json:"ref_audio,omitempty"`
	RefText        string `json:"ref_text,omitempty"`
	Language       string `json:"language"`
	ResponseFormat string `json:"response_format"`
	MaxNewTokens   int    `json:"max_new_tokens"`
	// Never sent: instructions (400 on these models), seed, sample_rate (only
	// 8000/24000; ffmpeg resamples once at the end), speed (a post-hoc
	// time-stretch that raised whisper CER from ~1% to 3–4%),
	// x_vector_only_mode (the Russian sidecar refuses it: the LoRA was trained
	// on cloning with a transcript), stress (the sidecar's marks stay on).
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

// TruncatedError is the Russian server's answer to a generation that ran out
// of tokens before the model ended the utterance: HTTP 500 "Qwen3-TTS Base
// did not emit codec EOS before its token budget (N/M codec tokens); the
// generated audio is incomplete.", with no audio. It is a property of this
// text and this take, not an outage: it is neither retried by the client nor
// ErrUnavailable.
type TruncatedError struct {
	Generated int // codec tokens generated (N)
	Budget    int // the token budget that ran out (M)
	Message   string
}

func (e *TruncatedError) Error() string {
	return fmt.Sprintf("tts: generation cut off at %d/%d codec tokens: %s", e.Generated, e.Budget, e.Message)
}

// ContextFull reports that the 2048-token context ended the generation before
// max_new_tokens did (N < M; measured: N = 2048 minus the voice's prompt, 1939
// for albus865 and 1934 for ruls-2826, whatever the text). The same text will
// hit it again; a take that hit max_new_tokens (N = M) may not.
func (e *TruncatedError) ContextFull() bool { return e.Generated < e.Budget }

// truncatedRe matches the Russian server's out-of-tokens message (vLLM-Omni
// v0.30.0, Qwen3-TTS Base).
var truncatedRe = regexp.MustCompile(`did not emit codec EOS before its token budget \((\d+)/(\d+) codec tokens\)`)

// asTruncated recognises a TruncatedError in a 5xx answer.
func asTruncated(apiErr *APIError) (*TruncatedError, bool) {
	m := truncatedRe.FindStringSubmatch(apiErr.Message)
	if m == nil {
		return nil, false
	}
	gen, err1 := strconv.Atoi(m[1])
	budget, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return nil, false
	}
	return &TruncatedError{Generated: gen, Budget: budget, Message: apiErr.Message}, true
}

// Speak synthesizes ONE short chunk with a voice the server offers by name.
// It is SpeakAs with ServerVoice(voice).
func (c *Client) Speak(ctx context.Context, text, voice string) (Speech, error) {
	return c.SpeakAs(ctx, text, ServerVoice(voice))
}

// SpeakAs synthesizes ONE short chunk (a few sentences, ≤ ~600 runes) in
// voice: a server voice by name, or a reference recording cloned for this
// request.
//
// It asks for raw pcm — no container to parse — and validates the body
// against the token header when the server sends one (which catches
// truncated transfers), else checks that it is a whole number of tokens.
// Network errors, timeouts, 429 and 5xx are retried with backoff and, if they
// persist, returned wrapping ErrUnavailable — except the Russian server's
// out-of-tokens 500, returned at once as *TruncatedError. Other 4xx mean the
// request itself is wrong and are returned at once as *APIError. A Truncated
// result is NOT an error: the caller decides what to do with it.
func (c *Client) SpeakAs(ctx context.Context, text string, voice Voice) (Speech, error) {
	if strings.TrimSpace(text) == "" {
		return Speech{}, errors.New("tts: empty input")
	}
	limit := MaxNewTokens(text)
	req := speechRequest{
		Input:          text,
		Language:       c.language,
		ResponseFormat: "pcm",
		MaxNewTokens:   limit,
	}
	switch {
	case voice.Ref != nil:
		req.RefAudio, req.RefText = voice.Ref.dataURL, voice.Ref.text
	case voice.Name != "":
		req.Voice = voice.Name
	default:
		return Speech{}, errors.New("tts: no voice given")
	}
	body, err := json.Marshal(req)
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
		if resp.StatusCode >= 500 {
			// The model ran out of tokens: the service is fine, and the same
			// request is likely to run out again.
			if te, ok := asTruncated(apiErr); ok {
				return Speech{}, 0, false, te
			}
		}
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

// decodeSpeech validates a 200 pcm body: against the token headers when the
// server sends them, else by its length alone.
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
	inferred := outTok < 0
	if inferred {
		// No header to validate against (the Russian sidecar passes back only
		// the content headers), but the length→tokens relation is exact, so
		// a body cut mid-token is still caught and the count still known.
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
	return Speech{PCM: pcm, OutputTokens: outTok, TotalTokens: max(totalTok, 0), MaxNewTokens: limit, Inferred: inferred}, nil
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
// ErrUnavailable. Reference voices are not listed: they live in the request.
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
