package digest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
)

// scriptedLLM answers the outline prompt with a fixed outline and every other
// prompt with a section-length Russian text, which is all Run needs to reach
// the save / announce / hook steps.
type scriptedLLM struct{}

func (scriptedLLM) Name() string { return "scripted" }

func (scriptedLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	prompt := req.Contents[0].Parts[0].Text
	text := strings.TrimSpace(strings.Repeat("Инженеры спорят о том, как устроена система и почему она ломается. ", 30))
	if strings.Contains(prompt, "planning today's long-form daily review") {
		text = `{"title":"Главное","lead":"Коротко.","sections":[{"heading":"Тема","focus":"Суть.","stories":[1,2],"query":""}]}`
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{Content: genai.NewContentFromText(text, genai.RoleModel)}, nil)
	}
}

// eventLog records the order of side effects across the fakes.
type eventLog struct{ events []string }

func (l *eventLog) add(format string, args ...any) {
	l.events = append(l.events, fmt.Sprintf(format, args...))
}

type fakeDigestStore struct {
	log         *eventLog
	saveErr     error
	announceErr error
	saved       domain.Digest
	onSave      func() // runs once the digest is saved (e.g. a SIGTERM landing then)
}

func (f *fakeDigestStore) RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error) {
	var out []domain.Summary
	for i := range 5 {
		out = append(out, domain.Summary{
			StoryID: fmt.Sprint(i), Title: fmt.Sprintf("История %d", i),
			ArticleURL: fmt.Sprintf("https://example.com/%d", i), Text: "Суть истории.",
		})
	}
	return out, nil
}

func (f *fakeDigestStore) SaveDigest(ctx context.Context, d domain.Digest) (int64, error) {
	f.log.add("save")
	if f.saveErr != nil {
		return 0, f.saveErr
	}
	f.saved = d
	if f.onSave != nil {
		f.onSave()
	}
	return 42, nil
}

func (f *fakeDigestStore) SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error {
	if err := ctx.Err(); err != nil { // as pgx does on a cancelled context
		f.log.add("announce-aborted %v", err)
		return err
	}
	f.log.add("announce %d %d", digestID, messageID)
	return f.announceErr
}

func (f *fakeDigestStore) SlugTaken(ctx context.Context, slug string) (bool, error) {
	return false, nil
}

func (f *fakeDigestStore) LastDigestAt(ctx context.Context) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

type fakePublisher struct {
	log        *eventLog
	publishErr error
}

func (f *fakePublisher) PublishDigest(ctx context.Context, text string) (int64, error) {
	if err := ctx.Err(); err != nil { // as net/http does on a cancelled request
		f.log.add("publish-aborted %v", err)
		return 0, err
	}
	f.log.add("publish")
	if f.publishErr != nil {
		return 0, f.publishErr
	}
	return 777, nil
}

func (f *fakePublisher) Pin(ctx context.Context, messageID int64) error {
	if err := ctx.Err(); err != nil {
		f.log.add("pin-aborted %v", err)
		return err
	}
	f.log.add("pin %d", messageID)
	return nil
}

// The podcast worker hangs off OnPublished and replies to the stored
// announcement, so the hook must fire after the announcement id is stored —
// and must still fire when announcing (or storing its id) fails, but never
// when the digest itself was not saved.
func TestRunStoresAnnouncementAndFiresHook(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name        string
		saveErr     error
		publishErr  error
		announceErr error
		wantErr     bool
		want        []string
	}{
		{
			name: "announced",
			want: []string{"save", "publish", "announce 42 777", "pin 777", "hook"},
		},
		{
			name:        "storing the announcement id fails",
			announceErr: boom,
			want:        []string{"save", "publish", "announce 42 777", "pin 777", "hook"},
		},
		{
			name:       "telegram announce fails",
			publishErr: boom,
			wantErr:    true,
			want:       []string{"save", "publish", "hook"},
		},
		{
			name:    "save fails",
			saveErr: boom,
			wantErr: true,
			want:    []string{"save"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &eventLog{}
			st := &fakeDigestStore{log: log, saveErr: tc.saveErr, announceErr: tc.announceErr}
			pub := &fakePublisher{log: log, publishErr: tc.publishErr}
			g := New(scriptedLLM{}, nil, nil, st, pub, "Russian", "https://digest.example", "",
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			g.OnPublished(nil) // must be ignored, not called
			g.OnPublished(func() { log.add("hook") })

			until := time.Now()
			err := g.Run(context.Background(), until.Add(-24*time.Hour), until)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Run error = %v, wantErr %v", err, tc.wantErr)
			}
			if !slices.Equal(log.events, tc.want) {
				t.Errorf("events = %q\n want %q", log.events, tc.want)
			}
			if tc.saveErr == nil && (st.saved.Slug == "" || !strings.Contains(st.saved.Article, "## Тема")) {
				t.Errorf("saved digest looks wrong: slug=%q article=%.80q", st.saved.Slug, st.saved.Article)
			}
		})
	}
}

// A cancel landing right after the save (SIGTERM in a rolling update) must
// not leave the stored digest unannounced: nothing announces it later.
func TestRunAnnouncesAfterTheContextIsCancelled(t *testing.T) {
	log := &eventLog{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &fakeDigestStore{log: log, onSave: cancel}
	g := New(scriptedLLM{}, nil, nil, st, &fakePublisher{log: log}, "Russian", "https://digest.example", "",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.OnPublished(func() { log.add("hook") })
	until := time.Now()
	if err := g.Run(ctx, until.Add(-24*time.Hour), until); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []string{"save", "publish", "announce 42 777", "pin 777", "hook"}; !slices.Equal(log.events, want) {
		t.Errorf("events = %q, want %q", log.events, want)
	}
}

func TestRunWithoutHooks(t *testing.T) {
	log := &eventLog{}
	g := New(scriptedLLM{}, nil, nil, &fakeDigestStore{log: log}, &fakePublisher{log: log}, "Russian", "https://digest.example", "",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	until := time.Now()
	if err := g.Run(context.Background(), until.Add(-24*time.Hour), until); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []string{"save", "publish", "announce 42 777", "pin 777"}; !slices.Equal(log.events, want) {
		t.Errorf("events = %q, want %q", log.events, want)
	}
}
