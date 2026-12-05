package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"hackernews-summarizator/internal/domain"
)

// fakeStore serves one digest, the stories a test adds, and whatever podcast
// state a test sets.
type fakeStore struct {
	digest       domain.Digest
	stories      map[string]domain.Summary // by "source:id"
	podcast      domain.Podcast
	podcastOK    bool
	podcastErr   error
	podcastCalls int
}

func (f *fakeStore) ListDigests(context.Context, int, int) ([]domain.Digest, int, error) {
	return []domain.Digest{f.digest}, 1, nil
}

func (f *fakeStore) DigestBySlug(_ context.Context, slug string) (domain.Digest, *domain.DigestRef, *domain.DigestRef, error) {
	if slug != f.digest.Slug {
		return domain.Digest{}, nil, nil, errors.New("not found")
	}
	return f.digest, nil, nil, nil
}

func (f *fakeStore) ListStories(context.Context, domain.StoryFilter) ([]domain.Summary, int, error) {
	return nil, 0, nil
}

func (f *fakeStore) StoryByID(_ context.Context, source, id string) (domain.Summary, error) {
	if m, ok := f.stories[source+":"+id]; ok {
		return m, nil
	}
	return domain.Summary{}, errors.New("not found")
}

func (f *fakeStore) TopTags(context.Context, int) ([]domain.TagCount, error) { return nil, nil }

func (f *fakeStore) DigestPodcast(_ context.Context, digestID int64) (domain.Podcast, bool, error) {
	f.podcastCalls++
	if digestID != f.digest.ID {
		return domain.Podcast{}, false, nil
	}
	return f.podcast, f.podcastOK, f.podcastErr
}

var testMP3 = bytes.Repeat([]byte("ID3\x03\x00mp3-frame-"), 400)

const episode = "hn-digest-2026-09-29-2.mp3"

// podcastFixture lays out <tmp>/secret.mp3 next to <tmp>/podcasts/<episode>,
// so a traversal that escaped the directory would find something to serve.
func podcastFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "podcasts")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, episode), testMP3, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.mp3"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestServer(st Store, podcastDir string) http.Handler {
	assets := fstest.MapFS{
		"index.html": {Data: []byte(`<html><head><title>x</title></head><body><div id="root"></div></body></html>`)},
	}
	return NewServer(st, nil, assets, "https://digest.example", podcastDir, quietLogger()).Handler()
}

func get(h http.Handler, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPodcastServesFile(t *testing.T) {
	h := newTestServer(&fakeStore{}, podcastFixture(t))

	rec := get(h, "/podcasts/"+episode, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), testMP3) {
		t.Errorf("body is %d bytes, want the %d-byte file", rec.Body.Len(), len(testMP3))
	}
	for k, want := range map[string]string{
		"Content-Type":  "audio/mpeg",
		"Cache-Control": "public, max-age=86400",
		"Accept-Ranges": "bytes",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestPodcastRangeRequest(t *testing.T) {
	h := newTestServer(&fakeStore{}, podcastFixture(t))

	rec := get(h, "/podcasts/"+episode, map[string]string{"Range": "bytes=100-199"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), testMP3[100:200]) {
		t.Errorf("range body = %q", rec.Body.Bytes())
	}
	if got, want := rec.Header().Get("Content-Range"), "bytes 100-199/"+strconv.Itoa(len(testMP3)); got != want {
		t.Errorf("Content-Range = %q, want %q", got, want)
	}
	if got := rec.Header().Get("Content-Type"); got != "audio/mpeg" {
		t.Errorf("Content-Type = %q", got)
	}
}

func TestPodcastHead(t *testing.T) {
	h := newTestServer(&fakeStore{}, podcastFixture(t))

	req := httptest.NewRequest(http.MethodHead, "/podcasts/"+episode, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("HEAD = %d with %d body bytes", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(testMP3)) {
		t.Errorf("Content-Length = %q", got)
	}
}

func TestPodcastRejectsBadNames(t *testing.T) {
	dir := podcastFixture(t)
	// A symlink that passes the name check but leads out of the directory.
	if err := os.Symlink(filepath.Join(dir, "..", "secret.mp3"), filepath.Join(dir, "escape.mp3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir.mp3"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newTestServer(&fakeStore{}, dir)

	for _, target := range []string{
		"/podcasts/..%2Fsecret.mp3",
		"/podcasts/..%2F..%2Fetc%2Fpasswd",
		"/podcasts/%2e%2e%2Fsecret.mp3",
		"/podcasts/%2Fetc%2Fpasswd",
		"/podcasts/..%5Csecret.mp3",
		"/podcasts/HN-DIGEST.mp3",
		"/podcasts/Hn-digest-2026-09-29-2.mp3",
		"/podcasts/hn-digest-2026-09-29-2.MP3",
		"/podcasts/hn.digest.mp3",
		"/podcasts/-leading-dash.mp3",
		"/podcasts/.mp3",
		"/podcasts/.hidden.mp3",
		"/podcasts/hn-digest-2026-09-29-2.mp3.tmp",
		"/podcasts/hn_digest.mp3",
		"/podcasts/hn-digest-2026-09-29-2.wav",
		"/podcasts/missing.mp3",
		"/podcasts/escape.mp3",
		"/podcasts/subdir.mp3",
		"/podcasts/a/" + episode,
		"/podcasts/",
	} {
		t.Run(target, func(t *testing.T) {
			rec := get(h, target, nil)
			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", rec.Code)
			}
			if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), `<div id="root">`) {
				t.Errorf("served something: %q", rec.Body.String())
			}
		})
	}
}

// A raw "/../" is cleaned by the mux (redirect), never resolved on disk.
func TestPodcastDotDotPathIsNotServed(t *testing.T) {
	h := newTestServer(&fakeStore{}, podcastFixture(t))

	rec := get(h, "/podcasts/../secret.mp3", nil)
	// 301 before Go 1.27, 307 since: either way a redirect to the cleaned path.
	if (rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect) || rec.Header().Get("Location") != "/secret.mp3" {
		t.Errorf("got %d Location=%q, want the mux's clean-path redirect", rec.Code, rec.Header().Get("Location"))
	}
	if rec.Header().Get("Content-Type") == "audio/mpeg" || rec.Body.String() == "secret" {
		t.Errorf("served the file outside the podcast directory")
	}
}

func TestPodcastRouteDisabledWithoutDir(t *testing.T) {
	h := newTestServer(&fakeStore{}, "")

	rec := get(h, "/podcasts/"+episode, nil)
	if rec.Header().Get("Content-Type") == "audio/mpeg" {
		t.Fatalf("served audio with the route disabled")
	}
	// It falls through to the SPA, which renders its own not-found page.
	if !strings.Contains(rec.Body.String(), `<div id="root">`) {
		t.Errorf("expected the SPA shell, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestDigestPodcastField(t *testing.T) {
	dir := podcastFixture(t)
	digest := domain.Digest{ID: 7, Slug: "2026-09-29-2", Title: "Выпуск", Article: "Текст."}
	rendered := domain.Podcast{DigestID: 7, Status: domain.PodcastPublished, FileName: episode, DurationSec: 812, SizeBytes: 6512345}

	tests := []struct {
		name      string
		dir       string
		podcast   domain.Podcast
		ok        bool
		err       error
		want      *podcast
		wantCalls int
	}{
		{
			name: "rendered", dir: dir, podcast: rendered, ok: true,
			want:      &podcast{URL: "/podcasts/" + episode, DurationSec: 812, SizeBytes: 6512345},
			wantCalls: 1,
		},
		{
			name: "size falls back to the file", dir: dir, ok: true,
			podcast:   domain.Podcast{DigestID: 7, FileName: episode, DurationSec: 60},
			want:      &podcast{URL: "/podcasts/" + episode, DurationSec: 60, SizeBytes: int64(len(testMP3))},
			wantCalls: 1,
		},
		{name: "no podcast yet", dir: dir, wantCalls: 1},
		{name: "store error hides the player", dir: dir, podcast: rendered, ok: true, err: errors.New("db down"), wantCalls: 1},
		{name: "row without a file", dir: dir, ok: true, podcast: domain.Podcast{DigestID: 7, Status: domain.PodcastPending}, wantCalls: 1},
		{name: "file missing on disk", dir: dir, ok: true, podcast: domain.Podcast{DigestID: 7, FileName: "hn-digest-gone.mp3"}, wantCalls: 1},
		{name: "unservable name", dir: dir, ok: true, podcast: domain.Podcast{DigestID: 7, FileName: "../secret.mp3"}, wantCalls: 1},
		{name: "route disabled", dir: "", podcast: rendered, ok: true, wantCalls: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{digest: digest, podcast: tt.podcast, podcastOK: tt.ok, podcastErr: tt.err}
			rec := get(newTestServer(st, tt.dir), "/api/digests/"+digest.Slug, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}

			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			field, present := raw["podcast"]
			if !present {
				t.Fatal(`"podcast" key missing; the contract says null, not absent`)
			}
			var got *podcast
			if err := json.Unmarshal(field, &got); err != nil {
				t.Fatal(err)
			}
			switch {
			case tt.want == nil && got != nil:
				t.Errorf("podcast = %+v, want null", *got)
			case tt.want != nil && (got == nil || *got != *tt.want):
				t.Errorf("podcast = %s, want %+v", field, *tt.want)
			}
			if st.podcastCalls != tt.wantCalls {
				t.Errorf("DigestPodcast called %d times, want %d", st.podcastCalls, tt.wantCalls)
			}
		})
	}
}

func TestDigestPodcastWireNames(t *testing.T) {
	dir := podcastFixture(t)
	st := &fakeStore{
		digest:    domain.Digest{ID: 1, Slug: "s"},
		podcast:   domain.Podcast{DigestID: 1, FileName: episode, DurationSec: 812, SizeBytes: 6512345},
		podcastOK: true,
	}
	rec := get(newTestServer(st, dir), "/api/digests/s", nil)
	want := `"podcast":{"url":"/podcasts/` + episode + `","durationSec":812,"sizeBytes":6512345}`
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("body = %s\nwant it to contain %s", rec.Body.String(), want)
	}
}
