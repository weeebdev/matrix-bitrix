package bitrix

import (
	"net/http"
	"sync"
	"time"
)

// Portal firewalls (FortiGate IPS on portal.ecc.kz) ban source IPs that send bursts of requests,
// and a ban takes the bridge down until someone unblocks the IP by hand. Every request to the
// portal, including the push websocket dial, goes through this limiter, so no bug or reconnect
// loop can turn into a burst.
const (
	requestRate  = 2 // requests per second, sustained
	requestBurst = 10
)

type rateLimiter struct {
	lock   sync.Mutex
	tokens float64
	last   time.Time
	rate   float64
	burst  float64
}

func newRateLimiter(rate, burst float64) *rateLimiter {
	return &rateLimiter{tokens: burst, rate: rate, burst: burst}
}

// reserve takes one token and returns how long the caller has to wait before using it.
func (rl *rateLimiter) reserve(now time.Time) time.Duration {
	rl.lock.Lock()
	defer rl.lock.Unlock()
	if !rl.last.IsZero() {
		rl.tokens = min(rl.burst, rl.tokens+now.Sub(rl.last).Seconds()*rl.rate)
	}
	rl.last = now
	rl.tokens--
	if rl.tokens >= 0 {
		return 0
	}
	return time.Duration(-rl.tokens / rl.rate * float64(time.Second))
}

type rateLimitedTransport struct {
	base    http.RoundTripper
	limiter *rateLimiter
}

func (t *rateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if wait := t.limiter.reserve(time.Now()); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return t.base.RoundTrip(req)
}
