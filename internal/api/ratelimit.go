package api

import (
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxRateLimiterEntries = 10000
	maxXFFHops            = 32
	maxFallbackIPLen      = 128
)

var cgnatCIDR = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

type rateWindow struct {
	count int
	reset time.Time
}

// userRateLimiter enforces fixed-window quotas keyed by user ID, IP, or global circuit breaker key.
type userRateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	lastSweep time.Time
	users     map[string]rateWindow
}

func newUserRateLimiter(limit int, window time.Duration) *userRateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	return &userRateLimiter{
		limit:  limit,
		window: window,
		users:  make(map[string]rateWindow),
	}
}

// CanAllow reports whether key currently has remaining capacity without consuming a token.
func (l *userRateLimiter) CanAllow(key string) bool {
	return l.Remaining(key) > 0
}

// Remaining returns the number of remaining tokens for key in the current window.
func (l *userRateLimiter) Remaining(key string) int {
	if l == nil || l.limit <= 0 {
		return int(^uint(0) >> 1)
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.users[key]
	if !ok || !now.Before(w.reset) {
		return l.limit
	}
	rem := l.limit - w.count
	if rem < 0 {
		return 0
	}
	return rem
}

func (l *userRateLimiter) Allow(key string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.users == nil {
		l.users = make(map[string]rateWindow)
	}
	window := l.window
	if window <= 0 {
		window = time.Minute
	}

	if len(l.users) > 2000 && (len(l.users) >= maxRateLimiterEntries || now.Sub(l.lastSweep) >= time.Second) {
		l.lastSweep = now
		for k, win := range l.users {
			if !now.Before(win.reset) {
				delete(l.users, k)
			}
		}
	}

	w, ok := l.users[key]
	if !ok || !now.Before(w.reset) {
		if !ok && len(l.users) >= maxRateLimiterEntries {
			l.evictOldestLocked(len(l.users) - maxRateLimiterEntries + 1)
		}
		l.users[key] = rateWindow{count: 1, reset: now.Add(window)}
		return true
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	l.users[key] = w
	return true
}

func (l *userRateLimiter) evictOldestLocked(n int) {
	if n <= 0 || len(l.users) == 0 {
		return
	}
	type entry struct {
		key   string
		reset time.Time
	}
	all := make([]entry, 0, len(l.users))
	for k, w := range l.users {
		all = append(all, entry{key: k, reset: w.reset})
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].reset.Before(all[j].reset)
	})
	if n > len(all) {
		n = len(all)
	}
	for i := 0; i < n; i++ {
		delete(l.users, all[i].key)
	}
}

func normalizeClientIP(ip net.IP) string {
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	// Group IPv6 clients by /64 subnet so single-allocation address rotation cannot bypass IP limiters.
	masked := ip.Mask(net.CIDRMask(64, 128))
	if masked == nil {
		return ip.String()
	}
	return masked.String() + "/64"
}

func isNonPublicClientIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsPrivate() ||
		ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() ||
		(cgnatCIDR != nil && cgnatCIDR.Contains(ip))
}

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	// Walk X-Forwarded-For right-to-left to pick the rightmost valid public IP
	// appended by trusted proxies (Cloud Run / GFE / Ingress), preventing client XFF spoofing.
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		var fallback string
		hops := 0
		for i := len(parts) - 1; i >= 0 && hops < maxXFFHops; i-- {
			hops++
			raw := strings.TrimSpace(parts[i])
			ip := net.ParseIP(raw)
			if ip == nil || ip.IsUnspecified() {
				continue
			}
			if fallback == "" {
				fallback = normalizeClientIP(ip)
			}
			if !isNonPublicClientIP(ip) {
				return normalizeClientIP(ip)
			}
		}
		if fallback != "" {
			return fallback
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		if ip := net.ParseIP(host); ip != nil {
			return normalizeClientIP(ip)
		}
		if len(host) > maxFallbackIPLen {
			return host[:maxFallbackIPLen]
		}
		return host
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if len(remote) > maxFallbackIPLen {
		return remote[:maxFallbackIPLen]
	}
	return remote
}
