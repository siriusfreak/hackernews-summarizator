package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"hackernews-summarizator/internal/domain"
)

type requestCall struct {
	source, id, via string
	user            int64
}

// fakeResearch answers Request and Status with what the test sets.
type fakeResearch struct {
	req     domain.ResearchRequest
	outcome domain.ResearchOutcome
	reqErr  error
	calls   []requestCall

	status      domain.ResearchRequest
	statusOK    bool
	statusErr   error
	statusCalls int
}

func (f *fakeResearch) Request(_ context.Context, source, id, via string, user int64) (domain.ResearchRequest, domain.ResearchOutcome, error) {
	f.calls = append(f.calls, requestCall{source, id, via, user})
	return f.req, f.outcome, f.reqErr
}

func (f *fakeResearch) Status(context.Context, string, string) (domain.ResearchRequest, bool, error) {
	f.statusCalls++
	return f.status, f.statusOK, f.statusErr
}

var (
	requestedAt = time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC)
	grapes      = domain.Summary{
		StoryID: "49883539", SourceName: "hackernews", Title: "California farmers are struggling to sell grapes",
		Text: "TL;DR: Виноград никому не нужен.", Tags: []string{"#Wine"},
	}
)

func storyStore() *fakeStore {
	return &fakeStore{stories: map[string]domain.Summary{"hackernews:49883539": grapes}}
}

// newResearchServer is newTestServer with the research service set. A nil
// *fakeResearch stays a nil interface, which is how the feature is off.
func newResearchServer(st Store, rs *fakeResearch) http.Handler {
	assets := fstest.MapFS{
		"index.html": {Data: []byte(`<html><head><title>x</title></head><body><div id="root"></div></body></html>`)},
	}
	var research Research
	if rs != nil {
		research = rs
	}
	return NewServer(st, research, assets, "https://digest.example", "", quietLogger()).Handler()
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

// field returns one top-level key of a JSON body, failing when it is absent:
// the contract says null, not missing.
func field(t *testing.T, rec *httptest.ResponseRecorder, key string) json.RawMessage {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	v, ok := raw[key]
	if !ok {
		t.Fatalf("%q key missing in %s", key, rec.Body.String())
	}
	return v
}

func assertJSONEqual(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expectation %q: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestStoryResearchField(t *testing.T) {
	tests := []struct {
		name        string
		rs          *fakeResearch
		wantField   string
		wantEnabled string
	}{
		{name: "feature off", rs: nil, wantField: `null`, wantEnabled: `false`},
		{name: "never requested", rs: &fakeResearch{}, wantField: `null`, wantEnabled: `true`},
		{
			name: "in progress",
			rs: &fakeResearch{statusOK: true, status: domain.ResearchRequest{
				Source: "hackernews", ExternalID: "49883539", Status: domain.ResearchRunning, RequestedAt: requestedAt,
			}},
			wantField:   `{"status":"running","digestSlug":"","requestedAt":"2026-09-30T10:00:00Z"}`,
			wantEnabled: `true`,
		},
		{
			name: "done",
			rs: &fakeResearch{statusOK: true, status: domain.ResearchRequest{
				Status: domain.ResearchDone, DigestID: 12, DigestSlug: "story-hackernews-49883539", RequestedAt: requestedAt,
			}},
			wantField:   `{"status":"done","digestSlug":"story-hackernews-49883539","requestedAt":"2026-09-30T10:00:00Z"}`,
			wantEnabled: `true`,
		},
		{
			name:        "lookup failure shows the story without it",
			rs:          &fakeResearch{statusOK: true, status: domain.ResearchRequest{Status: domain.ResearchDone}, statusErr: errors.New("db down")},
			wantField:   `null`,
			wantEnabled: `true`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(newResearchServer(storyStore(), tt.rs), http.MethodGet, "/api/stories/hackernews/49883539")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			assertJSONEqual(t, field(t, rec, "research"), tt.wantField)
			assertJSONEqual(t, field(t, rec, "researchEnabled"), tt.wantEnabled)
			// The story itself is unchanged by the new fields.
			assertJSONEqual(t, field(t, rec, "title"), `"California farmers are struggling to sell grapes"`)
			assertJSONEqual(t, field(t, rec, "id"), `"hackernews:49883539"`)
		})
	}
}

func TestStoryNotFoundSkipsResearchLookup(t *testing.T) {
	rs := &fakeResearch{}
	rec := do(newResearchServer(storyStore(), rs), http.MethodGet, "/api/stories/hackernews/1")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if rs.statusCalls != 0 {
		t.Errorf("Status called %d times for a missing story", rs.statusCalls)
	}
}

// The feed does one query per page; a research lookup per row would not.
func TestStoryListHasNoResearch(t *testing.T) {
	st := storyStore()
	rs := &fakeResearch{statusOK: true, status: domain.ResearchRequest{Status: domain.ResearchDone}}
	rec := do(newResearchServer(&listStore{fakeStore: st}, rs), http.MethodGet, "/api/stories")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "research") {
		t.Errorf("list carries research: %s", rec.Body.String())
	}
	if rs.statusCalls != 0 {
		t.Errorf("Status called %d times for the list", rs.statusCalls)
	}
}

type listStore struct{ *fakeStore }

func (l *listStore) ListStories(context.Context, domain.StoryFilter) ([]domain.Summary, int, error) {
	return []domain.Summary{grapes}, 1, nil
}

func TestRequestResearch(t *testing.T) {
	queued := domain.ResearchRequest{Source: "hackernews", ExternalID: "49883539", Status: domain.ResearchQueued, RequestedAt: requestedAt}
	done := domain.ResearchRequest{Status: domain.ResearchDone, DigestID: 12, DigestSlug: "story-hackernews-49883539", RequestedAt: requestedAt}

	tests := []struct {
		name       string
		rs         *fakeResearch
		wantCode   int
		wantBody   string
		wantCalled bool
	}{
		{
			name:     "created",
			rs:       &fakeResearch{req: queued, outcome: domain.ResearchCreated},
			wantCode: http.StatusAccepted, wantCalled: true,
			wantBody: `{"research":{"status":"queued","digestSlug":"","requestedAt":"2026-09-30T10:00:00Z"}}`,
		},
		{
			name:     "already queued",
			rs:       &fakeResearch{req: queued, outcome: domain.ResearchExisting},
			wantCode: http.StatusOK, wantCalled: true,
			wantBody: `{"research":{"status":"queued","digestSlug":"","requestedAt":"2026-09-30T10:00:00Z"}}`,
		},
		{
			name:     "already done",
			rs:       &fakeResearch{req: done, outcome: domain.ResearchExisting},
			wantCode: http.StatusOK, wantCalled: true,
			wantBody: `{"research":{"status":"done","digestSlug":"story-hackernews-49883539","requestedAt":"2026-09-30T10:00:00Z"}}`,
		},
		{
			name: "done without a slug reads it from Status",
			rs: &fakeResearch{
				req: domain.ResearchRequest{Status: domain.ResearchDone, DigestID: 12, RequestedAt: requestedAt}, outcome: domain.ResearchExisting,
				status: done, statusOK: true,
			},
			wantCode: http.StatusOK, wantCalled: true,
			wantBody: `{"research":{"status":"done","digestSlug":"story-hackernews-49883539","requestedAt":"2026-09-30T10:00:00Z"}}`,
		},
		{
			name:     "global cap",
			rs:       &fakeResearch{outcome: domain.ResearchLimited},
			wantCode: http.StatusTooManyRequests, wantCalled: true,
			wantBody: `{"error":"На сегодня лимит разборов исчерпан — попробуйте завтра."}`,
		},
		{
			name:     "user cap",
			rs:       &fakeResearch{outcome: domain.ResearchUserLimited},
			wantCode: http.StatusTooManyRequests, wantCalled: true,
			wantBody: `{"error":"На сегодня лимит разборов исчерпан — попробуйте завтра."}`,
		},
		{
			name:     "unknown story",
			rs:       &fakeResearch{outcome: domain.ResearchUnknownStory},
			wantCode: http.StatusNotFound, wantCalled: true,
			wantBody: `{"error":"материал не найден"}`,
		},
		{
			name:     "service says disabled",
			rs:       &fakeResearch{outcome: domain.ResearchDisabled},
			wantCode: http.StatusServiceUnavailable, wantCalled: true,
			wantBody: `{"error":"Разборы сейчас выключены."}`,
		},
		{
			name:     "feature off",
			rs:       nil,
			wantCode: http.StatusServiceUnavailable,
			wantBody: `{"error":"Разборы сейчас выключены."}`,
		},
		{
			name:     "service error",
			rs:       &fakeResearch{reqErr: errors.New("db down")},
			wantCode: http.StatusInternalServerError, wantCalled: true,
			wantBody: `{"error":"Не получилось принять заявку — попробуйте чуть позже."}`,
		},
		{
			name:     "unknown outcome",
			rs:       &fakeResearch{outcome: domain.ResearchOutcome(42)},
			wantCode: http.StatusInternalServerError, wantCalled: true,
			wantBody: `{"error":"Не получилось принять заявку — попробуйте чуть позже."}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(newResearchServer(storyStore(), tt.rs), http.MethodPost, "/api/stories/hackernews/49883539/research")
			if rec.Code != tt.wantCode {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantCode)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q", ct)
			}
			assertJSONEqual(t, rec.Body.Bytes(), tt.wantBody)

			if tt.rs == nil {
				return
			}
			var want []requestCall
			if tt.wantCalled {
				want = []requestCall{{"hackernews", "49883539", "site", 0}}
			}
			if !reflect.DeepEqual(tt.rs.calls, want) {
				t.Errorf("Request calls = %+v, want %+v", tt.rs.calls, want)
			}
		})
	}
}

// A POST another site's page made the visitor's browser send is refused
// before it reaches the service; the site's own page (and a client that is
// not a browser) gets through.
func TestRequestResearchCrossSite(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"the site's own page", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://digest.example"}, http.StatusAccepted},
		{"the dev proxy: same-origin to the browser", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://localhost:5173"}, http.StatusAccepted},
		{"origin only, ours", map[string]string{"Origin": "https://digest.example/"}, http.StatusAccepted},
		{"no browser headers (curl)", nil, http.StatusAccepted},
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"a sibling subdomain", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://x.digest.example"}, http.StatusForbidden},
		{"origin only, foreign", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"an opaque origin", map[string]string{"Origin": "null"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs := &fakeResearch{outcome: domain.ResearchCreated,
				req: domain.ResearchRequest{Status: domain.ResearchQueued, RequestedAt: requestedAt}}
			req := httptest.NewRequest(http.MethodPost, "/api/stories/hackernews/49883539/research", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			newResearchServer(storyStore(), rs).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if called := len(rs.calls) > 0; called != (tc.want != http.StatusForbidden) {
				t.Errorf("service called = %v", called)
			}
			if tc.want == http.StatusForbidden {
				assertJSONEqual(t, rec.Body.Bytes(), `{"error":"Разбор заказывается со страницы материала."}`)
			}
		})
	}
	// Without a configured origin the request's own host is the site's.
	h := NewServer(storyStore(), &fakeResearch{outcome: domain.ResearchCreated}, nil, "", "", quietLogger()).Handler()
	req := httptest.NewRequest(http.MethodPost, "http://preview.local:8080/api/stories/hackernews/49883539/research", nil)
	req.Header.Set("Origin", "http://preview.local:8080")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Errorf("own host without a base URL: status %d", rec.Code)
	}
}

func TestResearchEndpointIsPostOnly(t *testing.T) {
	rs := &fakeResearch{outcome: domain.ResearchCreated}
	h := newResearchServer(storyStore(), rs)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := do(h, method, "/api/stories/hackernews/49883539/research")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", method, rec.Code)
		}
		if rec.Header().Get("Allow") != http.MethodPost {
			t.Errorf("%s: Allow = %q", method, rec.Header().Get("Allow"))
		}
		if strings.Contains(rec.Body.String(), `<div id="root">`) || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s: answered with %q %q, want JSON", method, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
	if len(rs.calls) != 0 {
		t.Errorf("a non-POST request ordered research: %+v", rs.calls)
	}
}

func TestDigestKindAndStory(t *testing.T) {
	story := domain.Digest{
		ID: 12, Slug: "story-hackernews-49883539", Title: "Виноград никому не нужен", Article: "Текст.",
		Kind: domain.DigestStory, StorySource: "hackernews", StoryExternalID: "49883539",
	}
	tests := []struct {
		name      string
		digest    domain.Digest
		stories   map[string]domain.Summary
		wantKind  string
		wantStory string
	}{
		{
			name:     "daily",
			digest:   domain.Digest{ID: 1, Slug: "2026-09-29-2", Kind: domain.DigestDaily},
			wantKind: `"daily"`, wantStory: `null`,
		},
		{
			name:     "pre-phase-2 row without a kind",
			digest:   domain.Digest{ID: 1, Slug: "2026-09-29-2"},
			wantKind: `"daily"`, wantStory: `null`,
		},
		{
			name:      "deep dive",
			digest:    story,
			stories:   map[string]domain.Summary{"hackernews:49883539": grapes},
			wantKind:  `"story"`,
			wantStory: `{"source":"hackernews","externalId":"49883539","title":"California farmers are struggling to sell grapes"}`,
		},
		{
			name:      "deep dive whose story is gone keeps the link",
			digest:    story,
			wantKind:  `"story"`,
			wantStory: `{"source":"hackernews","externalId":"49883539","title":""}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{digest: tt.digest, stories: tt.stories}
			rec := do(newResearchServer(st, nil), http.MethodGet, "/api/digests/"+tt.digest.Slug)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			assertJSONEqual(t, field(t, rec, "kind"), tt.wantKind)
			assertJSONEqual(t, field(t, rec, "story"), tt.wantStory)
		})
	}
}

// switchable is a research service that says whether it takes requests, as
// research.Service does.
type switchable struct {
	*fakeResearch
	on bool
}

func (s switchable) Enabled() bool { return s.on }

// Switched off, the service still reports the deep dives written before, so
// the page links them but offers no button.
func TestStoryResearchWithServiceSwitchedOff(t *testing.T) {
	done := &fakeResearch{statusOK: true, status: domain.ResearchRequest{
		Status: domain.ResearchDone, DigestSlug: "story-hackernews-49883539", RequestedAt: requestedAt,
	}}
	for _, tt := range []struct {
		on          bool
		wantEnabled string
	}{{false, `false`}, {true, `true`}} {
		assets := fstest.MapFS{"index.html": {Data: []byte(`<html></html>`)}}
		h := NewServer(storyStore(), switchable{done, tt.on}, assets, "", "", quietLogger()).Handler()
		rec := do(h, http.MethodGet, "/api/stories/hackernews/49883539")
		assertJSONEqual(t, field(t, rec, "researchEnabled"), tt.wantEnabled)
		assertJSONEqual(t, field(t, rec, "research"),
			`{"status":"done","digestSlug":"story-hackernews-49883539","requestedAt":"2026-09-30T10:00:00Z"}`)
	}
}
