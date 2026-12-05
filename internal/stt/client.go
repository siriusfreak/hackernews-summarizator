// Package stt is the client for the in-cluster faster-whisper server
// (speaches, OpenAI-compatible /audio/transcriptions). The podcast renderer
// uses it as a QA ear: a TTS chunk that whisper cannot follow — mumbled,
// drawn out, preceded by a hum — is re-rendered before it reaches listeners.
package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
	"unicode"

	"hackernews-summarizator/internal/audio"
)

// ErrUnavailable marks transport failures (connection refused, timeouts, 5xx,
// 429). QA is optional, so a caller seeing it can switch whisper off for the
// rest of a render instead of paying the retries on every chunk.
var ErrUnavailable = errors.New("stt unavailable")

const (
	// requestTimeout: a 30 s chunk transcribes in about a second on the GPU;
	// the slack covers queueing behind the other QA worker.
	requestTimeout = 60 * time.Second
	// maxAttempts is low on purpose: a whisper failure only skips QA for a
	// chunk, it never fails the render, so waiting long buys nothing.
	maxAttempts = 2
	// hallucinationTailWords bounds how far from the end a known subtitle
	// hallucination may start ("Редактор субтитров А.Семкин Корректор …").
	hallucinationTailWords = 8
)

// hallucinations are subtitle credits whisper-large-v3-turbo invents on
// trailing silence (4 of 40 untrimmed vivian chunks said "Продолжение
// следует…"). Normalised: lowercase, ё→е, no punctuation.
var hallucinations = [][]string{
	{"продолжение", "следует"},
	{"субтитры", "сделал"},
	{"субтитры", "создавал"},
	{"редактор", "субтитров"},
	{"спасибо", "за", "просмотр"},
}

// Word is one recognised word with its time span in seconds from the start of
// the uploaded audio. Text is as whisper wrote it, punctuation included.
type Word struct {
	Text       string
	Start, End float64
}

// Transcript is whisper's reading of one clip, with trailing subtitle
// hallucinations already removed from both Text and Words.
type Transcript struct {
	Text  string
	Words []Word
}

// Client talks to one whisper server. It is safe for concurrent use; the
// caller keeps concurrency at 2 at most (the GPU is shared).
type Client struct {
	baseURL  string
	model    string
	language string
	http     *http.Client
	logger   *slog.Logger
	backoff  time.Duration
	timeout  time.Duration
}

// New builds a client. baseURL looks like
// "http://localhost:8000/v1" (any OpenAI-compatible /audio/transcriptions,
// e.g. speaches); model is e.g.
// "deepdml/faster-whisper-large-v3-turbo-ct2"; language is the ISO code
// whisper expects ("ru" — unlike the TTS server, which wants "Russian").
func New(baseURL, model, language string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		model:    model,
		language: language,
		http:     &http.Client{},
		logger:   logger,
		backoff:  time.Second,
		timeout:  requestTimeout,
	}
}

// Transcribe uploads mono 16-bit PCM as a WAV file and returns the transcript
// with word timestamps (verbose_json, word granularity).
//
// Send TRIMMED audio: on trailing silence whisper hallucinates subtitle
// credits, and leading silence shifts every timestamp. prompt (optional)
// primes the spelling of names in the clip.
func (c *Client) Transcribe(ctx context.Context, pcm []int16, sampleRate int, prompt string) (Transcript, error) {
	if len(pcm) == 0 {
		return Transcript{}, errors.New("stt: no audio")
	}
	if sampleRate <= 0 {
		return Transcript{}, fmt.Errorf("stt: invalid sample rate %d", sampleRate)
	}
	body, contentType, err := c.form(audio.EncodeWAV(pcm, sampleRate), prompt)
	if err != nil {
		return Transcript{}, fmt.Errorf("stt: build request: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			wait := c.backoff << (attempt - 2)
			wait += rand.N(wait/2 + 1)
			c.logger.Warn("stt: request failed, retrying", "attempt", attempt-1, "wait", wait, "err", lastErr)
			select {
			case <-ctx.Done():
				return Transcript{}, fmt.Errorf("stt: %w", ctx.Err())
			case <-time.After(wait):
			}
		}
		tr, retry, err := c.transcribeOnce(ctx, body, contentType)
		if err == nil {
			return tr, nil
		}
		if ctx.Err() != nil {
			return Transcript{}, fmt.Errorf("stt: %w", ctx.Err())
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return Transcript{}, lastErr
}

// form builds the multipart body. It is built once and replayed per attempt.
func (c *Client) form(wav []byte, prompt string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="chunk.wav"`)
	h.Set("Content-Type", "audio/wav")
	part, err := mw.CreatePart(h)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(wav); err != nil {
		return nil, "", err
	}

	fields := [][2]string{
		{"model", c.model},
		{"language", c.language},
		{"response_format", "verbose_json"},
		{"timestamp_granularities[]", "word"},
		// Greedy decoding: QA wants what is there, not a creative guess.
		{"temperature", "0"},
	}
	if prompt != "" {
		fields = append(fields, [2]string{"prompt", prompt})
	}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func (c *Client) transcribeOnce(ctx context.Context, body []byte, contentType string) (Transcript, bool, error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.baseURL+"/audio/transcriptions", bytes.NewReader(body))
	if err != nil {
		return Transcript{}, false, fmt.Errorf("stt: build request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := c.http.Do(req)
	if err != nil {
		return Transcript{}, true, fmt.Errorf("stt request: %w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return Transcript{}, true, fmt.Errorf("stt read response: %w: %w", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := errorMessage(data)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return Transcript{}, true, fmt.Errorf("%w: whisper returned %d: %s", ErrUnavailable, resp.StatusCode, msg)
		}
		return Transcript{}, false, fmt.Errorf("stt: whisper returned %d: %s", resp.StatusCode, msg)
	}

	tr, err := c.decode(data)
	if err != nil {
		return Transcript{}, false, err
	}
	return tr, false, nil
}

type wireWord struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

type verboseJSON struct {
	Text     string     `json:"text"`
	Words    []wireWord `json:"words"`
	Segments []struct {
		Words []wireWord `json:"words"`
	} `json:"segments"`
}

func (c *Client) decode(data []byte) (Transcript, error) {
	var v verboseJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return Transcript{}, fmt.Errorf("stt: decode verbose_json: %w", err)
	}
	wire := v.Words
	if len(wire) == 0 {
		// Some servers only nest words inside segments.
		for _, s := range v.Segments {
			wire = append(wire, s.Words...)
		}
	}
	words := make([]Word, 0, len(wire))
	for _, w := range wire {
		if t := strings.TrimSpace(w.Word); t != "" {
			words = append(words, Word{Text: t, Start: w.Start, End: w.End})
		}
	}
	tr := Transcript{Text: strings.TrimSpace(v.Text), Words: words}

	stripped := stripHallucination(tr)
	if len(stripped.Words) != len(tr.Words) || stripped.Text != tr.Text {
		c.logger.Debug("stt: dropped a subtitle hallucination", "heard", tr.Text, "kept", stripped.Text)
	}
	return stripped, nil
}

// stripHallucination cuts a known subtitle credit off the end of the
// transcript. Left in, it would make an empty tail look like speech to the
// renderer's "does the audio end in silence" check.
func stripHallucination(tr Transcript) Transcript {
	fields := strings.Fields(tr.Text)
	if cut := hallucinationStart(fields); cut < len(fields) {
		tr.Text = strings.Join(fields[:cut], " ")
	}
	texts := make([]string, len(tr.Words))
	for i, w := range tr.Words {
		texts[i] = w.Text
	}
	if cut := hallucinationStart(texts); cut < len(texts) {
		tr.Words = tr.Words[:cut]
	}
	return tr
}

// hallucinationStart returns the index where a known hallucination starts
// within the last few tokens, or len(tokens) if there is none.
func hallucinationStart(tokens []string) int {
	for i := max(0, len(tokens)-hallucinationTailWords); i < len(tokens); i++ {
		for _, phrase := range hallucinations {
			if i+len(phrase) > len(tokens) {
				continue
			}
			match := true
			for j, want := range phrase {
				if normalize(tokens[i+j]) != want {
					match = false
					break
				}
			}
			if match {
				return i
			}
		}
	}
	return len(tokens)
}

func normalize(token string) string {
	token = strings.TrimFunc(strings.ToLower(token), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return strings.ReplaceAll(token, "ё", "е")
}

// errorMessage extracts {"error":{"message"}} or {"detail"} (FastAPI), else
// the start of the raw body.
func errorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Detail any `json:"detail"`
	}
	if json.Unmarshal(body, &e) == nil {
		if e.Error.Message != "" {
			return e.Error.Message
		}
		if e.Detail != nil {
			return fmt.Sprint(e.Detail)
		}
	}
	msg := strings.TrimSpace(string(body))
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}
