package main

import (
	"testing"
	"time"
)

func mustLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	return loc
}

func TestNextRunPicksSoonestConfiguredTime(t *testing.T) {
	loc := mustLoc(t)
	times := []string{"06:00", "20:00"}

	cases := []struct {
		now  string
		want string
	}{
		{"2026-08-01T03:00:00", "2026-08-01T06:00:00"},
		{"2026-08-01T06:30:00", "2026-08-01T20:00:00"},
		{"2026-08-01T20:00:00", "2026-08-02T06:00:00"}, // exactly on time → next slot
		{"2026-08-01T23:30:00", "2026-08-02T06:00:00"}, // wraps past midnight
	}

	for _, tc := range cases {
		now, err := time.ParseInLocation("2006-01-02T15:04:05", tc.now, loc)
		if err != nil {
			t.Fatalf("parse now: %v", err)
		}
		got, err := nextRun(now, times, loc)
		if err != nil {
			t.Fatalf("nextRun: %v", err)
		}
		want, _ := time.ParseInLocation("2006-01-02T15:04:05", tc.want, loc)
		if !got.Equal(want) {
			t.Errorf("now=%s: got %s, want %s", tc.now, got, want)
		}
	}
}

// The dedup window guards against a restart re-firing the same slot. With two
// runs a day it must stay below the gap between them, or the second run of the
// day would be skipped as "already published recently".
func TestDedupWindowAllowsTwoRunsPerDay(t *testing.T) {
	loc := mustLoc(t)

	got := dedupWindow([]string{"06:00", "20:00"}, loc)

	if got != 5*time.Hour { // smallest gap is 10h (20:00 → 06:00)
		t.Errorf("got %v, want 5h", got)
	}
	if got >= 10*time.Hour {
		t.Errorf("window %v would suppress the second daily digest", got)
	}
}

func TestDedupWindowSingleTimeStaysDaily(t *testing.T) {
	if got := dedupWindow([]string{"20:00"}, mustLoc(t)); got != 20*time.Hour {
		t.Errorf("got %v, want 20h", got)
	}
}
