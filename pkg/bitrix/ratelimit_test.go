package bitrix

import (
	"testing"
	"time"
)

func TestRateLimiter(t *testing.T) {
	rl := newRateLimiter(2, 10)
	now := time.Unix(1000, 0)
	for i := range 10 {
		if w := rl.reserve(now); w != 0 {
			t.Fatalf("request %d within burst waited %v", i, w)
		}
	}
	if w := rl.reserve(now); w < 400*time.Millisecond || w > 600*time.Millisecond {
		t.Errorf("11th request should wait ~0.5s, got %v", w)
	}
	// 100 back-to-back requests can't go faster than the sustained rate.
	var last time.Duration
	for range 100 {
		last = rl.reserve(now)
	}
	if last < 45*time.Second {
		t.Errorf("100 extra requests at 2/s should queue ~50s, last waits %v", last)
	}
	// Tokens refill over time, capped at the burst.
	later := now.Add(time.Hour)
	rl2 := newRateLimiter(2, 10)
	rl2.reserve(now)
	for i := range 10 {
		if w := rl2.reserve(later); w != 0 {
			t.Fatalf("refilled request %d waited %v", i, w)
		}
	}
	if w := rl2.reserve(later); w == 0 {
		t.Error("refill must be capped at the burst")
	}
}

func TestPullRetryDelay(t *testing.T) {
	for attempt, want := range map[int]time.Duration{1: 2 * time.Second, 3: 8 * time.Second, 8: 256 * time.Second, 20: 5 * time.Minute} {
		for range 20 {
			d := pullRetryDelay(attempt)
			if d < want*8/10 || d > want*12/10 {
				t.Fatalf("attempt %d: %v not within 20%% of %v", attempt, d, want)
			}
		}
	}
}
