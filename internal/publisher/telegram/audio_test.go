package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "123456:SECRET-token"

// capture is one sendAudio request as the server saw it.
type capture struct {
	path   string
	fields map[string]string
	files  map[string]filePart
}

type filePart struct {
	name        string
	contentType string
	data        []byte
}

// parseUpload reads a multipart sendAudio request the way the Bot API does.
func parseUpload(t *testing.T, r *http.Request) capture {
	t.Helper()
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" {
		t.Fatalf("content type %q: %v", r.Header.Get("Content-Type"), err)
	}
	c := capture{path: r.URL.Path, fields: map[string]string{}, files: map[string]filePart{}}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		data, err := io.ReadAll(p)
		if err != nil {
			t.Fatalf("read part %s: %v", p.FormName(), err)
		}
		if p.FileName() != "" {
			c.files[p.FormName()] = filePart{name: p.FileName(), contentType: p.Header.Get("Content-Type"), data: data}
			continue
		}
		c.fields[p.FormName()] = string(data)
	}
	return c
}

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClientWithOptions(testToken, "@hn_digest", "https://digest.example", "", WithAPIBase(srv.URL+"/"))
	c.retryBackoff = time.Millisecond
	return c
}

func okReply(w http.ResponseWriter, id int64) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + strconv.FormatInt(id, 10) + `,"audio":{"duration":812}}}`))
}

func TestSendAudioSendsEveryField(t *testing.T) {
	var got capture
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = parseUpload(t, r)
		okReply(w, 777)
	})

	mp3 := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x64}, 1000)
	cover := []byte{0xFF, 0xD8, 0xFF, 0xE0, 'j', 'p', 'g'}
	caption := `<b>Дайджест &amp; «кавычки»</b>` + "\n" + `<a href="https://digest.example/digests/2026-09-29-2">Текст выпуска</a> · 13 мин`

	id, err := c.SendAudio(context.Background(), Audio{
		FileName:    "hn-digest-2026-09-29-2.mp3",
		Data:        mp3,
		Title:       "Вечерний выпуск, двадцать девятое сентября",
		Performer:   "Дайджест Хакер Ньюс",
		DurationSec: 812,
		Caption:     caption,
		Thumbnail:   cover,
		ReplyTo:     4242,
	})
	if err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if id != 777 {
		t.Errorf("message id = %d, want 777", id)
	}

	if want := "/bot" + testToken + "/sendAudio"; got.path != want {
		t.Errorf("path = %q, want %q", got.path, want)
	}
	wantFields := map[string]string{
		"chat_id":              "@hn_digest",
		"disable_notification": "true",
		"caption":              caption,
		"parse_mode":           "HTML",
		"title":                "Вечерний выпуск, двадцать девятое сентября",
		"performer":            "Дайджест Хакер Ньюс",
		"duration":             "812",
	}
	for k, want := range wantFields {
		if got.fields[k] != want {
			t.Errorf("field %s = %q, want %q", k, got.fields[k], want)
		}
	}

	var rp struct {
		MessageID                int64 `json:"message_id"`
		AllowSendingWithoutReply *bool `json:"allow_sending_without_reply"`
	}
	if err := json.Unmarshal([]byte(got.fields["reply_parameters"]), &rp); err != nil {
		t.Fatalf("reply_parameters %q: %v", got.fields["reply_parameters"], err)
	}
	if rp.MessageID != 4242 || rp.AllowSendingWithoutReply == nil || !*rp.AllowSendingWithoutReply {
		t.Errorf("reply_parameters = %s", got.fields["reply_parameters"])
	}
	if _, ok := got.fields["reply_to_message_id"]; ok {
		t.Error("legacy reply_to_message_id sent alongside reply_parameters")
	}

	audio, ok := got.files["audio"]
	if !ok {
		t.Fatal("no audio file part")
	}
	if audio.name != "hn-digest-2026-09-29-2.mp3" || audio.contentType != "audio/mpeg" || !bytes.Equal(audio.data, mp3) {
		t.Errorf("audio part = %q %q %d bytes", audio.name, audio.contentType, len(audio.data))
	}
	thumb, ok := got.files["thumbnail"]
	if !ok {
		t.Fatal("no thumbnail file part")
	}
	if thumb.contentType != "image/jpeg" || !bytes.Equal(thumb.data, cover) {
		t.Errorf("thumbnail part = %q %q %d bytes", thumb.name, thumb.contentType, len(thumb.data))
	}
}

func TestSendAudioOmitsUnsetOptionalFields(t *testing.T) {
	var got capture
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = parseUpload(t, r)
		okReply(w, 1)
	})

	if _, err := c.SendAudio(context.Background(), Audio{Data: []byte("mp3")}); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	for _, k := range []string{"caption", "parse_mode", "title", "performer", "duration", "reply_parameters"} {
		if v, ok := got.fields[k]; ok {
			t.Errorf("unset %s was sent as %q", k, v)
		}
	}
	if _, ok := got.files["thumbnail"]; ok {
		t.Error("thumbnail part sent without a thumbnail")
	}
	if got.files["audio"].name != "podcast.mp3" {
		t.Errorf("default file name = %q", got.files["audio"].name)
	}
	if got.fields["chat_id"] != "@hn_digest" {
		t.Errorf("chat_id = %q", got.fields["chat_id"])
	}
	// A standalone post (no ReplyTo) is silent too, not only a reply.
	if got.fields["disable_notification"] != "true" {
		t.Errorf("disable_notification = %q, want \"true\"", got.fields["disable_notification"])
	}
}

func TestSendAudioRejectsBeforeUploading(t *testing.T) {
	var hits atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		okReply(w, 1)
	})

	longVisible := strings.Repeat("я", maxCaptionLen+1)
	tests := []struct {
		name    string
		audio   Audio
		wantErr string
	}{
		{"empty audio", Audio{}, "empty audio"},
		{"over 50 MB", Audio{Data: make([]byte, maxAudioBytes+1)}, "limit"},
		{"caption over 1024 visible chars", Audio{Data: []byte("x"), Caption: longVisible}, "caption"},
		// &amp; is one visible character, but five bytes of markup.
		{"entities count once", Audio{Data: []byte("x"), Caption: strings.Repeat("&amp;", maxCaptionLen+1)}, "caption"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.SendAudio(context.Background(), tt.audio)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("invalid uploads reached the API %d times", n)
	}
}

func TestCaptionLenCountsVisibleText(t *testing.T) {
	tests := []struct {
		caption string
		want    int
	}{
		{"", 0},
		{"Подкаст", 7},
		{`<a href="https://digest.example/digests/2026-09-29-2">Текст</a>`, 5},
		{"<b>A &amp; B</b>", 5},
		{"🎧", 2}, // UTF-16 surrogate pair
	}
	for _, tt := range tests {
		if got := captionLen(tt.caption); got != tt.want {
			t.Errorf("captionLen(%q) = %d, want %d", tt.caption, got, tt.want)
		}
	}

	// A caption right at the limit whose markup pushes the raw length past it
	// is still valid.
	a := Audio{Data: []byte("x"), Caption: `<a href="https://digest.example/x">` + strings.Repeat("ж", maxCaptionLen) + `</a>`}
	if err := a.validate(); err != nil {
		t.Errorf("caption at the visible limit rejected: %v", err)
	}
}

func TestSendAudioRetriesAfterFloodWait(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got := parseUpload(t, r)
		mu.Lock()
		bodies = append(bodies, got.files["audio"].data)
		n := len(bodies)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`))
			return
		}
		okReply(w, 99)
	})

	mp3 := bytes.Repeat([]byte("frame"), 2000)
	start := time.Now()
	id, err := c.SendAudio(context.Background(), Audio{FileName: "a.mp3", Data: mp3})
	if err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if id != 99 {
		t.Errorf("id = %d, want 99", id)
	}
	if took := time.Since(start); took < time.Second {
		t.Errorf("retried after %s, before retry_after elapsed", took)
	}
	if len(bodies) != 2 {
		t.Fatalf("attempts = %d, want 2", len(bodies))
	}
	for i, b := range bodies {
		if !bytes.Equal(b, mp3) {
			t.Errorf("attempt %d carried %d audio bytes, want the full %d", i+1, len(b), len(mp3))
		}
	}
}

func TestSendAudioLongFloodWaitIsReturned(t *testing.T) {
	var hits atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Too Many Requests: retry after 3600","parameters":{"retry_after":3600}}`))
	})

	_, err := c.SendAudio(context.Background(), Audio{Data: []byte("x")})
	if err == nil || !strings.Contains(err.Error(), "retry after") {
		t.Fatalf("err = %v, want a flood-wait error", err)
	}
	if hits.Load() != 1 {
		t.Errorf("attempts = %d, want 1 (an hour-long wait belongs to the worker)", hits.Load())
	}
}

func TestSendAudioRetriesNetworkErrors(t *testing.T) {
	var hits atomic.Int32
	var last capture
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			// Drop the connection mid-request, like a proxy reset.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		last = parseUpload(t, r)
		okReply(w, 5)
	})

	mp3 := bytes.Repeat([]byte{1, 2, 3}, 50_000)
	id, err := c.SendAudio(context.Background(), Audio{FileName: "b.mp3", Data: mp3})
	if err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	if id != 5 || hits.Load() != 2 {
		t.Errorf("id = %d after %d attempts, want 5 after 2", id, hits.Load())
	}
	if !bytes.Equal(last.files["audio"].data, mp3) {
		t.Errorf("retry carried %d audio bytes, want %d", len(last.files["audio"].data), len(mp3))
	}
}

func TestSendAudioDoesNotRetryAPIErrors(t *testing.T) {
	var hits atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
	})

	_, err := c.SendAudio(context.Background(), Audio{Data: []byte("x"), Caption: "<b>"})
	if err == nil || !strings.Contains(err.Error(), "can't parse entities") {
		t.Fatalf("err = %v, want the API description", err)
	}
	if hits.Load() != 1 {
		t.Errorf("attempts = %d, want 1", hits.Load())
	}
}

func TestSendAudioReportsNonJSONErrors(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte("<html>413 Request Entity Too Large</html>"))
	})

	_, err := c.SendAudio(context.Background(), Audio{Data: []byte("x")})
	if err == nil || !strings.Contains(err.Error(), "413") || !strings.Contains(err.Error(), "Entity Too Large") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendAudioErrorsNeverContainToken(t *testing.T) {
	// A closed port: every attempt fails at the transport, whose *url.Error
	// would print the URL with the token in it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c := NewClientWithOptions(testToken, "@c", "", "", WithAPIBase("http://"+addr))
	c.retryBackoff = time.Millisecond

	_, err = c.SendAudio(context.Background(), Audio{Data: []byte("x")})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks the bot token: %v", err)
	}
	if !strings.Contains(err.Error(), "giving up after 3 attempts") {
		t.Errorf("err = %v, want all attempts used", err)
	}

	// The text path shares the transport and must be just as quiet.
	_, err = c.PublishDigest(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("PublishDigest err = %v", err)
	}
}

func TestSendAudioStopsWhenContextEnds(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":60}}`))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.SendAudio(ctx, Audio{Data: []byte("x")})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("kept waiting %s after the context ended", took)
	}
}

// The e2e check reroutes the whole client, not just uploads.
func TestWithAPIBaseAppliesToTextCalls(t *testing.T) {
	var path string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		okReply(w, 31)
	})

	id, err := c.PublishDigest(context.Background(), "<b>Дайджест</b>")
	if err != nil || id != 31 {
		t.Fatalf("PublishDigest = %d, %v", id, err)
	}
	if path != "/bot"+testToken+"/sendMessage" {
		t.Errorf("path = %q", path)
	}

	if NewClient("t", "c", "", "").apiBase != defaultAPIBase {
		t.Error("NewClient no longer defaults to the public Bot API")
	}
}
