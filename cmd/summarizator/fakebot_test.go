package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBotAPI stands in for the Telegram Bot API behind
// telegram.WithAPIBase: getUpdates hands out the updates a test queued, and
// every other call is recorded and answered the way Telegram answers it, so
// the service runs unchanged and nothing reaches the real channel.
type fakeBotAPI struct {
	token string
	// Message ids the fake gives the posts it is sent.
	sendMessageID, sendAudioID int64

	mu         sync.Mutex
	updates    []fakeUpdate
	calls      []botCall
	polls      int      // getUpdates calls
	allowed    []string // allowed_updates of the last getUpdates
	badPaths   []string // requests outside /bot<token>/<method>
	notify     chan struct{}
	lastUpdate int64
}

type fakeUpdate struct {
	id        int64
	body      map[string]any
	delivered time.Time // zero until getUpdates handed it out
}

// botCall is one recorded Bot API call. JSON calls fill Body; multipart
// calls (sendAudio) fill Fields and Files.
type botCall struct {
	Method string
	At     time.Time
	Body   map[string]any
	Fields map[string]string
	Files  map[string]botFile
}

type botFile struct {
	Name, ContentType string
	Data              []byte
}

func newFakeBotAPI(token string) *fakeBotAPI {
	return &fakeBotAPI{token: token, sendMessageID: 900, sendAudioID: 901, notify: make(chan struct{}, 1)}
}

// press queues a press of an inline button under message msgID of chat.
func (f *fakeBotAPI) press(callbackID string, userID, chat, msgID int64, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastUpdate++
	f.updates = append(f.updates, fakeUpdate{id: f.lastUpdate, body: map[string]any{
		"update_id": f.lastUpdate,
		"callback_query": map[string]any{
			"id":            callbackID,
			"from":          map[string]any{"id": userID, "is_bot": false, "first_name": "E2E"},
			"chat_instance": "e2e",
			"data":          data,
			"message": map[string]any{
				"message_id": msgID,
				"date":       time.Now().Add(-time.Hour).Unix(),
				"chat":       map[string]any{"id": chat, "type": "channel"},
			},
		},
	}})
}

// delivered reports when getUpdates handed out update n (1-based), zero
// until it did.
func (f *fakeBotAPI) delivered(n int) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < 1 || n > len(f.updates) {
		return time.Time{}
	}
	return f.updates[n-1].delivered
}

func (f *fakeBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+f.token+"/")
	if !ok || method == "" || strings.Contains(method, "/") {
		f.mu.Lock()
		f.badPaths = append(f.badPaths, r.URL.Path)
		f.mu.Unlock()
		http.Error(w, `{"ok":false,"error_code":404,"description":"Not Found"}`, http.StatusNotFound)
		return
	}
	if method == "getUpdates" {
		f.getUpdates(w, r)
		return
	}

	call := botCall{Method: method, At: time.Now()}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, `{"ok":false,"error_code":400,"description":"bad multipart"}`, http.StatusBadRequest)
			return
		}
		call.Fields, call.Files = map[string]string{}, map[string]botFile{}
		for k, v := range r.MultipartForm.Value {
			call.Fields[k] = v[0]
		}
		for k, fhs := range r.MultipartForm.File {
			fh, err := fhs[0].Open()
			if err != nil {
				continue
			}
			data, _ := io.ReadAll(fh)
			fh.Close()
			call.Files[k] = botFile{Name: fhs[0].Filename, ContentType: fhs[0].Header.Get("Content-Type"), Data: data}
		}
	} else {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &call.Body)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	select {
	case f.notify <- struct{}{}:
	default:
	}

	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "sendMessage":
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"date":%d,"chat":{"id":%s,"type":"channel"}}}`,
			f.sendMessageID, time.Now().Unix(), jsonNumber(call.Body["chat_id"]))
	case "sendAudio":
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"date":%d}}`, f.sendAudioID, time.Now().Unix())
	case "editMessageReplyMarkup":
		// A channel post's edit answers with the edited message.
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%s,"date":%d}}`, jsonNumber(call.Body["message_id"]), time.Now().Unix())
	case "answerCallbackQuery":
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	default:
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":"Bad Request: the fake Bot API does not serve %s"}`, method)
	}
}

// getUpdates long-polls like Telegram, briefly: it returns the queued
// updates from offset on as soon as there are any, or none after a second.
func (f *fakeBotAPI) getUpdates(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Offset         int64    `json:"offset"`
		AllowedUpdates []string `json:"allowed_updates"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.polls++
	f.allowed = req.AllowedUpdates
	f.mu.Unlock()

	deadline := time.Now().Add(time.Second)
	for {
		f.mu.Lock()
		var out []map[string]any
		for i := range f.updates {
			if f.updates[i].id >= req.Offset {
				out = append(out, f.updates[i].body)
				if f.updates[i].delivered.IsZero() {
					f.updates[i].delivered = time.Now()
				}
			}
		}
		f.mu.Unlock()
		if len(out) > 0 || time.Now().After(deadline) || r.Context().Err() != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": append([]map[string]any{}, out...)})
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// callsOf returns the recorded calls of method, oldest first.
func (f *fakeBotAPI) callsOf(method string) []botCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []botCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// methods lists every method called besides getUpdates, in order.
func (f *fakeBotAPI) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return out
}

func (f *fakeBotAPI) pollState() (polls int, allowed []string, badPaths []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls, slices.Clone(f.allowed), slices.Clone(f.badPaths)
}

// waitCall waits until the n-th (1-based) call of method arrives.
func (f *fakeBotAPI) waitCall(ctx context.Context, t *testing.T, method string, n int, timeout time.Duration) botCall {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		if calls := f.callsOf(method); len(calls) >= n {
			return calls[n-1]
		}
		select {
		case <-f.notify:
		case <-time.After(200 * time.Millisecond):
		case <-deadline.C:
			t.Fatalf("no %s #%d within %v; calls so far: %v", method, n, timeout, f.methods())
		case <-ctx.Done():
			t.Fatalf("waiting for %s #%d: %v; calls so far: %v", method, n, ctx.Err(), f.methods())
		}
	}
}

// jsonNumber renders a decoded JSON value back as a JSON literal for the
// fake's answers.
func jsonNumber(v any) string {
	b, err := json.Marshal(v)
	if err != nil || v == nil {
		return "0"
	}
	return string(b)
}

// str reads a nested string out of a decoded JSON body; "" when absent.
func str(m map[string]any, path ...string) string {
	v := dig(m, path...)
	s, _ := v.(string)
	return s
}

// num reads a nested number out of a decoded JSON body; 0 when absent.
func num(m map[string]any, path ...string) int64 {
	switch v := dig(m, path...).(type) {
	case float64:
		return int64(v)
	case string:
		var n int64
		_, _ = fmt.Sscan(v, &n)
		return n
	}
	return 0
}

func dig(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}
