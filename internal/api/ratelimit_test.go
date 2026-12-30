package api

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	allowTestClientIP = true
}

func TestUserRateLimiterBasicsAndDefaults(t *testing.T) {
	t.Run("nil receiver fails open", func(t *testing.T) {
		var lim *userRateLimiter
		if !lim.Allow("k") {
			t.Fatal("expected nil limiter Allow to return true")
		}
		if !lim.CanAllow("k") {
			t.Fatal("expected nil limiter CanAllow to return true")
		}
		if got := lim.Remaining("k"); got != math.MaxInt {
			t.Fatalf("expected nil limiter Remaining = %d, got %d", math.MaxInt, got)
		}
	})

	t.Run("negative limit disables cap", func(t *testing.T) {
		lim := newUserRateLimiter(-1, time.Second)
		for i := 0; i < 5; i++ {
			if !lim.CanAllow("u1") {
				t.Fatalf("iter %d: expected CanAllow=true for negative limit", i)
			}
			if !lim.Allow("u1") {
				t.Fatalf("iter %d: expected Allow=true for negative limit", i)
			}
		}
		if got := lim.Remaining("u1"); got != math.MaxInt {
			t.Fatalf("expected Remaining = %d for negative limit, got %d", math.MaxInt, got)
		}
	})

	t.Run("zero limit fails closed", func(t *testing.T) {
		lim := newUserRateLimiter(0, time.Second)
		if lim.CanAllow("u1") {
			t.Fatal("expected CanAllow=false for zero limit")
		}
		if got := lim.Remaining("u1"); got != 0 {
			t.Fatalf("expected Remaining=0 for zero limit, got %d", got)
		}
		if lim.Allow("u1") {
			t.Fatal("expected Allow=false for zero limit")
		}
	})

	t.Run("non-positive window defaults to one minute", func(t *testing.T) {
		for _, w := range []time.Duration{0, -5 * time.Second} {
			lim := newUserRateLimiter(3, w)
			if lim.window != time.Minute {
				t.Fatalf("newUserRateLimiter(3, %v).window = %v, want %v", w, lim.window, time.Minute)
			}
		}

		// Zero-value struct with nil users map and zero window initializes lazily.
		lim := &userRateLimiter{limit: 1}
		if !lim.Allow("lazy") {
			t.Fatal("expected first Allow on zero-value map/window limiter to succeed")
		}
		if lim.Allow("lazy") {
			t.Fatal("expected second Allow on limit=1 limiter to fail")
		}
		lim.mu.Lock()
		reset := lim.users["lazy"].reset
		lim.mu.Unlock()
		if rem := time.Until(reset); rem < 50*time.Second || rem > time.Minute+time.Second {
			t.Fatalf("expected fallback ~1m window, got remaining=%v", rem)
		}
	})
}

func TestUserRateLimiterBoundariesAndWindowReset(t *testing.T) {
	lim := newUserRateLimiter(3, 50*time.Millisecond)

	// Before any call, Remaining reports full limit and CanAllow does not consume.
	for i := 0; i < 3; i++ {
		if !lim.CanAllow("alice") {
			t.Fatal("expected CanAllow=true before consuming")
		}
		if got := lim.Remaining("alice"); got != 3 {
			t.Fatalf("expected Remaining=3, got %d", got)
		}
	}

	// Exact boundary: calls 1..3 allowed, call 4 denied; bob stays independent.
	for i := 1; i <= 3; i++ {
		if !lim.Allow("alice") {
			t.Fatalf("call %d: expected Allow=true", i)
		}
		wantRem := 3 - i
		if got := lim.Remaining("alice"); got != wantRem {
			t.Fatalf("after call %d: Remaining = %d, want %d", i, got, wantRem)
		}
	}
	if lim.CanAllow("alice") {
		t.Fatal("expected CanAllow=false when exhausted")
	}
	if lim.Allow("alice") {
		t.Fatal("call 4: expected Allow=false when exhausted")
	}
	if got := lim.Remaining("alice"); got != 0 {
		t.Fatalf("expected Remaining=0 when exhausted, got %d", got)
	}
	if !lim.Allow("bob") {
		t.Fatal("expected independent key bob to be allowed")
	}
	if got := lim.Remaining("bob"); got != 2 {
		t.Fatalf("expected bob Remaining=2, got %d", got)
	}

	// Remaining clamps to 0 if count somehow exceeds limit.
	lim.mu.Lock()
	lim.users["over"] = rateWindow{count: 10, reset: time.Now().Add(time.Minute)}
	lim.mu.Unlock()
	if got := lim.Remaining("over"); got != 0 {
		t.Fatalf("expected Remaining clamped to 0 when count>limit, got %d", got)
	}

	// Exact reset boundary (reset <= now) restores capacity immediately.
	lim.mu.Lock()
	lim.users["alice"] = rateWindow{count: 3, reset: time.Now()}
	lim.mu.Unlock()
	if got := lim.Remaining("alice"); got != 3 {
		t.Fatalf("expected Remaining=3 at reset boundary, got %d", got)
	}
	if !lim.CanAllow("alice") {
		t.Fatal("expected CanAllow=true at reset boundary")
	}
	if !lim.Allow("alice") {
		t.Fatal("expected Allow=true at reset boundary")
	}
	if got := lim.Remaining("alice"); got != 2 {
		t.Fatalf("expected Remaining=2 after window reset consume, got %d", got)
	}

	// Real wall-clock window expiry.
	time.Sleep(60 * time.Millisecond)
	if got := lim.Remaining("alice"); got != 3 {
		t.Fatalf("expected Remaining=3 after wall-clock window expiry, got %d", got)
	}
	if !lim.Allow("alice") {
		t.Fatal("expected Allow=true after wall-clock window expiry")
	}
}

func TestUserRateLimiterSaturationAndPurge(t *testing.T) {
	t.Run("fails closed for unseen keys when saturated with active windows", func(t *testing.T) {
		lim := newUserRateLimiter(2, time.Minute)
		future := time.Now().Add(time.Minute)
		lim.mu.Lock()
		for i := 0; i < maxRateLimiterEntries; i++ {
			lim.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: future}
		}
		lim.peakSize = maxRateLimiterEntries
		lim.mu.Unlock()

		if lim.Allow("brand-new-key") {
			t.Fatal("expected unseen key to fail closed when limiter map is saturated")
		}
		// Existing key with remaining capacity is still permitted.
		if !lim.Allow("k-0") {
			t.Fatal("expected existing key with remaining capacity to succeed while saturated")
		}
		// Existing key now exhausted is denied.
		if lim.Allow("k-0") {
			t.Fatal("expected exhausted existing key to be denied")
		}
	})

	t.Run("purges expired entries and rebuilds map after major shrinkage", func(t *testing.T) {
		lim := newUserRateLimiter(2, time.Minute)
		past := time.Now().Add(-time.Second)
		future := time.Now().Add(time.Minute)
		lim.mu.Lock()
		for i := 0; i < maxRateLimiterEntries; i++ {
			reset := past
			if i < 10 {
				reset = future
			}
			lim.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: reset}
		}
		lim.peakSize = maxRateLimiterEntries
		lim.lastSweep = time.Now().Add(-2 * time.Second)
		lim.mu.Unlock()

		if !lim.Allow("after-purge") {
			t.Fatal("expected unseen key to succeed once expired entries are purged")
		}
		lim.mu.Lock()
		size := len(lim.users)
		peak := lim.peakSize
		lim.mu.Unlock()
		if size != 11 {
			t.Fatalf("expected 11 live entries after purge, got %d", size)
		}
		if peak != 11 {
			t.Fatalf("expected peakSize reset to 11 after map rebuild, got %d", peak)
		}
	})

	t.Run("periodic sweep triggers above 2000 entries after 1s", func(t *testing.T) {
		lim := newUserRateLimiter(2, time.Minute)
		past := time.Now().Add(-time.Second)
		future := time.Now().Add(time.Minute)
		lim.mu.Lock()
		for i := 0; i < 2005; i++ {
			reset := past
			if i < 50 {
				reset = future
			}
			lim.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: reset}
		}
		lim.peakSize = 2005
		lim.lastSweep = time.Now().Add(-2 * time.Second)
		lim.mu.Unlock()

		if !lim.Allow("k-0") {
			t.Fatal("expected active key k-0 to succeed while triggering periodic sweep")
		}
		lim.mu.Lock()
		size := len(lim.users)
		lim.mu.Unlock()
		if size != 50 {
			t.Fatalf("expected 50 live entries after periodic sweep, got %d", size)
		}
	})
}

func TestUserRateLimiterConcurrency(t *testing.T) {
	const limit = 25
	const goroutines = 80

	lim := newUserRateLimiter(limit, time.Minute)
	start := make(chan struct{})
	var allowed atomic.Int64
	var denied atomic.Int64
	var wg sync.WaitGroup

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			// Exercise concurrent readers alongside Allow on the contested key.
			_ = lim.CanAllow("hot")
			_ = lim.Remaining("hot")
			if lim.Allow("hot") {
				allowed.Add(1)
			} else {
				denied.Add(1)
			}
			// Exercise independent keys simultaneously.
			if !lim.Allow(fmt.Sprintf("cold-%d", id)) {
				t.Errorf("independent key cold-%d unexpectedly denied", id)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != limit {
		t.Fatalf("allowed = %d, want exactly %d", got, limit)
	}
	if got := denied.Load(); got != goroutines-limit {
		t.Fatalf("denied = %d, want %d", got, goroutines-limit)
	}
	if rem := lim.Remaining("hot"); rem != 0 {
		t.Fatalf("Remaining(hot) = %d, want 0", rem)
	}
}

func TestNormalizeAndClassifyClientIP(t *testing.T) {
	if got := normalizeClientIP(nil); got != "" {
		t.Fatalf("normalizeClientIP(nil) = %q, want empty", got)
	}
	if got := normalizeClientIP(net.ParseIP("203.0.113.42")); got != "203.0.113.42" {
		t.Fatalf("normalizeClientIP(v4) = %q, want 203.0.113.42", got)
	}
	if got := normalizeClientIP(net.ParseIP("::ffff:198.51.100.7")); got != "198.51.100.7" {
		t.Fatalf("normalizeClientIP(v4-mapped) = %q, want 198.51.100.7", got)
	}
	a := normalizeClientIP(net.ParseIP("2606:4700:4700:1111::1"))
	b := normalizeClientIP(net.ParseIP("2606:4700:4700:1111:aaaa:bbbb:cccc:dddd"))
	c := normalizeClientIP(net.ParseIP("2606:4700:4700:1112::1"))
	if a != "2606:4700:4700:1111::/64" || a != b {
		t.Fatalf("expected same /64 normalization: a=%q b=%q", a, b)
	}
	if c == a || c != "2606:4700:4700:1112::/64" {
		t.Fatalf("expected distinct /64 normalization: c=%q", c)
	}

	nonPublic := []string{
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"fc00::1",
		"127.0.0.1",
		"::1",
		"169.254.1.1",
		"fe80::1",
		"224.0.0.1",
		"ff02::1",
		"239.1.2.3",
		"ff05::1",
		"0.0.0.0",
		"::",
		"100.64.0.1",
		"100.127.255.254",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"100::1",
	}
	for _, s := range nonPublic {
		if !isNonPublicClientIP(net.ParseIP(s)) {
			t.Errorf("isNonPublicClientIP(%s) = false, want true", s)
		}
	}
	if !isNonPublicClientIP(nil) {
		t.Error("isNonPublicClientIP(nil) = false, want true")
	}

	public := []string{
		"8.8.8.8",
		"100.63.255.255",
		"100.128.0.0",
		"198.17.255.255",
		"198.20.0.0",
		"203.0.113.9",
		"2606:4700:4700::1111",
	}
	for _, s := range public {
		if isNonPublicClientIP(net.ParseIP(s)) {
			t.Errorf("isNonPublicClientIP(%s) = true, want false", s)
		}
	}
}

func TestIsTrustedProxyRemoteAddr(t *testing.T) {
	t.Run("without K_SERVICE", func(t *testing.T) {
		t.Setenv("K_SERVICE", "   ")
		cases := []struct {
			addr string
			want bool
		}{
			{"", false},
			{"not-an-ip:80", false},
			{"127.0.0.1:8080", true},
			{"127.0.0.1", true},
			{"[::1]:8080", true},
			{"10.1.2.3:443", true},
			{"172.20.0.1:80", true},
			{"192.168.5.5:80", true},
			{"169.254.169.254:80", true},
			{"100.64.0.10:8080", true},
			{"192.0.2.1:1234", true}, // httptest default
			{"203.0.113.9:1234", false},
			{"8.8.8.8:443", false},
		}
		for _, tc := range cases {
			if got := isTrustedProxyRemoteAddr(tc.addr); got != tc.want {
				t.Errorf("isTrustedProxyRemoteAddr(%q) = %v, want %v", tc.addr, got, tc.want)
			}
		}
	})

	t.Run("with K_SERVICE set trusts any remote addr", func(t *testing.T) {
		t.Setenv("K_SERVICE", "shelfbox-api")
		if !isTrustedProxyRemoteAddr("203.0.113.9:1234") {
			t.Fatal("expected K_SERVICE to trust proxy remote addr")
		}
	})
}

func TestClientIPFromRequest(t *testing.T) {
	t.Setenv("K_SERVICE", "")

	if got := clientIPFromRequest(nil); got != "" {
		t.Fatalf("clientIPFromRequest(nil) = %q, want empty", got)
	}

	t.Run("untrusted peer ignores spoofed XFF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "203.0.113.55:4321"
		req.Header.Set("X-Forwarded-For", "8.8.8.8")
		if got := clientIPFromRequest(req); got != "203.0.113.55" {
			t.Fatalf("got %q, want 203.0.113.55", got)
		}
	})

	t.Run("trusted peer picks rightmost public IP", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.1:8080"
		req.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.20, 100.64.0.5, 10.1.1.1, garbage, 0.0.0.0")
		if got := clientIPFromRequest(req); got != "198.51.100.20" {
			t.Fatalf("got %q, want 198.51.100.20", got)
		}
	})

	t.Run("all non-public hops fall back to rightmost valid normalized IP", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("X-Forwarded-For", "10.0.0.1, 192.168.1.9, invalid, ::")
		if got := clientIPFromRequest(req); got != "192.168.1.9" {
			t.Fatalf("got %q, want 192.168.1.9", got)
		}
	})

	t.Run("all invalid or unspecified hops fall back to remote addr", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("X-Forwarded-For", "bad, 0.0.0.0, ::")
		if got := clientIPFromRequest(req); got != "127.0.0.1" {
			t.Fatalf("got %q, want 127.0.0.1", got)
		}
	})

	t.Run("IPv6 XFF grouped by /64 and IPv4-mapped unwrapped", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("X-Forwarded-For", "2606:4700:4700:abcd::99")
		if got := clientIPFromRequest(req); got != "2606:4700:4700:abcd::/64" {
			t.Fatalf("got %q, want 2606:4700:4700:abcd::/64", got)
		}

		req.Header.Set("X-Forwarded-For", "::ffff:198.51.100.88")
		if got := clientIPFromRequest(req); got != "198.51.100.88" {
			t.Fatalf("got %q, want 198.51.100.88", got)
		}
	})

	t.Run("stops scanning after maxXFFHops", func(t *testing.T) {
		hops := make([]string, maxXFFHops+1)
		hops[0] = "198.51.100.123" // beyond maxXFFHops from right
		for i := 1; i < len(hops); i++ {
			hops[i] = fmt.Sprintf("10.0.0.%d", i)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:8080"
		req.Header.Set("X-Forwarded-For", strings.Join(hops, ", "))
		want := fmt.Sprintf("10.0.0.%d", maxXFFHops)
		if got := clientIPFromRequest(req); got != want {
			t.Fatalf("got %q, want %q (should stop at maxXFFHops=%d)", got, want, maxXFFHops)
		}
	})

	t.Run("non-IP and bare RemoteAddr truncation", func(t *testing.T) {
		longHost := strings.Repeat("a", maxFallbackIPLen+20)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = longHost + ":8080"
		if got := clientIPFromRequest(req); len(got) != maxFallbackIPLen || got != longHost[:maxFallbackIPLen] {
			t.Fatalf("host:port fallback len=%d, want %d", len(got), maxFallbackIPLen)
		}

		req.RemoteAddr = longHost
		if got := clientIPFromRequest(req); len(got) != maxFallbackIPLen || got != longHost[:maxFallbackIPLen] {
			t.Fatalf("bare fallback len=%d, want %d", len(got), maxFallbackIPLen)
		}

		req.RemoteAddr = "client-host:8080"
		if got := clientIPFromRequest(req); got != "client-host" {
			t.Fatalf("got %q, want client-host", got)
		}

		req.RemoteAddr = ""
		if got := clientIPFromRequest(req); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})
}

func TestUserRateLimiterMonotonicSweepAndZeroValueRace(t *testing.T) {
	lim := newUserRateLimiter(5, time.Minute)
	past := time.Now().Add(-time.Second)
	future := time.Now().Add(time.Minute)

	lim.mu.Lock()
	for i := 0; i < maxRateLimiterEntries; i++ {
		reset := past
		if i < 20 {
			reset = future
		}
		lim.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: reset}
	}
	lim.peakSize = maxRateLimiterEntries
	lim.lastSweep = time.Now().Add(-2 * time.Second)
	prevSweep := lim.lastSweep
	lim.mu.Unlock()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			key := fmt.Sprintf("new-%d", id)
			_ = lim.Remaining(key)
			_ = lim.CanAllow(key)
			_ = lim.Allow(key)
			_ = lim.Remaining("k-0")
		}(g)
	}
	close(start)
	wg.Wait()

	lim.mu.Lock()
	afterSweep := lim.lastSweep
	size := len(lim.users)
	peak := lim.peakSize
	lim.mu.Unlock()

	if afterSweep.Before(prevSweep) {
		t.Fatalf("lastSweep moved backwards: prev=%v after=%v", prevSweep, afterSweep)
	}
	if size != 44 {
		t.Fatalf("expected 20 active + 24 new entries after purge, got %d", size)
	}
	if peak != 44 {
		t.Fatalf("expected peakSize rebuilt to 44, got %d", peak)
	}
}
