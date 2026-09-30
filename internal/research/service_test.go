package research

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeRequestStore records RequestResearch calls and answers with outcome.
type fakeRequestStore struct {
	calls   []requestCall
	outcome domain.ResearchOutcome
	req     domain.ResearchRequest
	err     error

	statusCalls int
	status      domain.ResearchRequest
	statusOK    bool
	statusErr   error
}

type requestCall struct {
	source, id, via                  string
	requester                        int64
	dailyLimit, userLimit, siteLimit int
}

func (f *fakeRequestStore) RequestResearch(_ context.Context, source, externalID, via string, requesterID int64, dailyLimit, userDailyLimit, siteDailyLimit int) (domain.ResearchRequest, domain.ResearchOutcome, error) {
	f.calls = append(f.calls, requestCall{source, externalID, via, requesterID, dailyLimit, userDailyLimit, siteDailyLimit})
	return f.req, f.outcome, f.err
}

func (f *fakeRequestStore) ResearchFor(context.Context, string, string) (domain.ResearchRequest, bool, error) {
	f.statusCalls++
	return f.status, f.statusOK, f.statusErr
}

func TestServiceRequest(t *testing.T) {
	queued := domain.ResearchRequest{Source: "hn", ExternalID: "42", Status: domain.ResearchQueued}
	cases := []struct {
		name       string
		cfg        ServiceConfig
		source, id string
		via        string
		requester  int64
		store      fakeRequestStore
		want       domain.ResearchOutcome
		wantErr    bool
		wantCall   *requestCall // nil = the store is not asked
		wantNotify int
	}{
		{
			name:   "created wakes the worker, limits from config",
			cfg:    ServiceConfig{Enabled: true, DailyLimit: 7, UserDailyLimit: 2, SiteDailyLimit: 1},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1001,
			store:      fakeRequestStore{outcome: domain.ResearchCreated, req: queued},
			want:       domain.ResearchCreated,
			wantCall:   &requestCall{"hn", "42", domain.ResearchViaTelegram, 1001, 7, 2, 1},
			wantNotify: 1,
		},
		{
			name:   "zero limits take the defaults",
			cfg:    ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1001,
			store:      fakeRequestStore{outcome: domain.ResearchCreated, req: queued},
			want:       domain.ResearchCreated,
			wantCall:   &requestCall{"hn", "42", domain.ResearchViaTelegram, 1001, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
			wantNotify: 1,
		},
		{
			name:   "site requests carry no user",
			cfg:    ServiceConfig{Enabled: true},
			source: " hn ", id: " 42 ", via: domain.ResearchViaSite, requester: 555,
			store:      fakeRequestStore{outcome: domain.ResearchCreated, req: queued},
			want:       domain.ResearchCreated,
			wantCall:   &requestCall{"hn", "42", domain.ResearchViaSite, 0, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
			wantNotify: 1,
		},
		{
			name:   "existing does not wake the worker",
			cfg:    ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1,
			store:    fakeRequestStore{outcome: domain.ResearchExisting, req: queued},
			want:     domain.ResearchExisting,
			wantCall: &requestCall{"hn", "42", domain.ResearchViaTelegram, 1, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
		},
		{
			name: "limited", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1,
			store:    fakeRequestStore{outcome: domain.ResearchLimited},
			want:     domain.ResearchLimited,
			wantCall: &requestCall{"hn", "42", domain.ResearchViaTelegram, 1, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
		},
		{
			name: "user limited", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1,
			store:    fakeRequestStore{outcome: domain.ResearchUserLimited},
			want:     domain.ResearchUserLimited,
			wantCall: &requestCall{"hn", "42", domain.ResearchViaTelegram, 1, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
		},
		{
			name: "unknown story is the store's answer", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "404", via: domain.ResearchViaSite,
			store:    fakeRequestStore{outcome: domain.ResearchUnknownStory},
			want:     domain.ResearchUnknownStory,
			wantCall: &requestCall{"hn", "404", domain.ResearchViaSite, 0, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
		},
		{
			name: "disabled asks nobody", cfg: ServiceConfig{Enabled: false},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1,
			store: fakeRequestStore{outcome: domain.ResearchCreated},
			want:  domain.ResearchDisabled,
		},
		{
			name: "empty id", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "  ", via: domain.ResearchViaSite,
			want: domain.ResearchUnknownStory,
		},
		{
			name: "empty source", cfg: ServiceConfig{Enabled: true},
			source: "", id: "42", via: domain.ResearchViaSite,
			want: domain.ResearchUnknownStory,
		},
		{
			name: "overlong id", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: strings.Repeat("9", maxIDLen+1), via: domain.ResearchViaSite,
			want: domain.ResearchUnknownStory,
		},
		{
			name: "unknown channel", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: "email",
			wantErr: true,
		},
		{
			name: "store error", cfg: ServiceConfig{Enabled: true},
			source: "hn", id: "42", via: domain.ResearchViaTelegram, requester: 1,
			store:    fakeRequestStore{err: errors.New("db down")},
			wantErr:  true,
			wantCall: &requestCall{"hn", "42", domain.ResearchViaTelegram, 1, DefaultDailyLimit, DefaultUserDailyLimit, DefaultSiteDailyLimit},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.store
			notified := 0
			svc := NewService(tc.cfg, &st, func() { notified++ }, quietLogger())
			req, got, err := svc.Request(context.Background(), tc.source, tc.id, tc.via, tc.requester)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %v", got)
				}
			} else {
				if err != nil {
					t.Fatalf("Request: %v", err)
				}
				if got != tc.want {
					t.Errorf("outcome %v, want %v", got, tc.want)
				}
				if got == domain.ResearchCreated && req != tc.store.req {
					t.Errorf("request %+v, want the store's %+v", req, tc.store.req)
				}
			}
			switch {
			case tc.wantCall == nil && len(st.calls) != 0:
				t.Errorf("store asked: %+v", st.calls)
			case tc.wantCall != nil && (len(st.calls) != 1 || st.calls[0] != *tc.wantCall):
				t.Errorf("store calls %+v, want [%+v]", st.calls, *tc.wantCall)
			}
			if notified != tc.wantNotify {
				t.Errorf("worker notified %d times, want %d", notified, tc.wantNotify)
			}
		})
	}
}

func TestServiceNilNotify(t *testing.T) {
	st := &fakeRequestStore{outcome: domain.ResearchCreated}
	svc := NewService(ServiceConfig{Enabled: true}, st, nil, nil)
	if _, o, err := svc.Request(context.Background(), "hn", "1", domain.ResearchViaSite, 0); err != nil || o != domain.ResearchCreated {
		t.Errorf("Request with no notify: %v %v", o, err)
	}
}

// A nil *Service is a switched-off one, so callers hold it unconditionally.
func TestNilService(t *testing.T) {
	var svc *Service
	if svc.Enabled() {
		t.Error("nil service enabled")
	}
	if _, o, err := svc.Request(context.Background(), "hn", "1", domain.ResearchViaTelegram, 1); err != nil || o != domain.ResearchDisabled {
		t.Errorf("Request on nil: %v %v", o, err)
	}
	if _, ok, err := svc.Status(context.Background(), "hn", "1"); err != nil || ok {
		t.Errorf("Status on nil: ok=%v err=%v", ok, err)
	}
	var noStore = NewService(ServiceConfig{Enabled: true}, nil, nil, nil)
	if noStore.Enabled() {
		t.Error("service without a store enabled")
	}
	if _, o, _ := noStore.Request(context.Background(), "hn", "1", domain.ResearchViaTelegram, 1); o != domain.ResearchDisabled {
		t.Errorf("Request without a store: %v", o)
	}
}

func TestServiceStatus(t *testing.T) {
	done := domain.ResearchRequest{Source: "hn", ExternalID: "1", Status: domain.ResearchDone, DigestID: 5,
		DigestSlug: "story-hn-1", RequestedAt: time.Now()}

	// Off, the deep dives written before are still reported.
	st := &fakeRequestStore{status: done, statusOK: true}
	svc := NewService(ServiceConfig{Enabled: false}, st, nil, quietLogger())
	got, ok, err := svc.Status(context.Background(), " hn ", "1")
	if err != nil || !ok || got != done {
		t.Errorf("Status = %+v ok=%v err=%v", got, ok, err)
	}

	st = &fakeRequestStore{}
	svc = NewService(ServiceConfig{Enabled: true}, st, nil, quietLogger())
	if _, ok, err := svc.Status(context.Background(), "hn", "2"); err != nil || ok {
		t.Errorf("no request: ok=%v err=%v", ok, err)
	}
	if _, ok, err := svc.Status(context.Background(), "hn", ""); err != nil || ok || st.statusCalls != 1 {
		t.Errorf("malformed id: ok=%v err=%v, store asked %d times (want only the earlier call)", ok, err, st.statusCalls)
	}

	st.statusErr = errors.New("db down")
	if _, _, err := svc.Status(context.Background(), "hn", "3"); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Errorf("store error: %v", err)
	}
}
