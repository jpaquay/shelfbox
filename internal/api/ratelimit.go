package api

import (
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxRateLimiterEntries = 10000
	maxXFFHops            = 32
	maxFallbackIPLen      = 128
)

var (
	cgnatCIDR = func() *net.IPNet {
		_, n, _ := net.ParseCIDR("100.64.0.0/10")
		return n
	}()
	extraReservedCIDRs = func() []*net.IPNet {
		cidrs := []string{
			"198.18.0.0/15",
			"240.0.0.0/4",
			"100::/64",
		}
		var out []*net.IPNet
		for _, c := range cidrs {
			if _, n, err := net.ParseCIDR(c); err == nil {
				out = append(out, n)
			}
		}
		return out
	}()
	httpTestClientIP  = net.ParseIP("192.0.2.1")
	allowTestClientIP = false
)

type rateWindow struct {
	count int
	reset time.Time
}

// userRateLimiter enforces fixed-window quotas keyed by user ID, IP, or global circuit breaker key.
// limit == 0 fails closed (0 capacity); limit < 0 disables the cap (unlimited).
type userRateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	lastSweep time.Time
	users     map[string]rateWindow
	peakSize  int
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
	if l == nil || l.limit < 0 {
		return int(^uint(0) >> 1)
	}
	if l.limit == 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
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

func (l *userRateLimiter) purgeExpiredLocked(now time.Time) {
	l.lastSweep = now
	for k, win := range l.users {
		if !now.Before(win.reset) {
			delete(l.users, k)
		}
	}
	// Rebuild map after major shrinkage so Go releases pinned hash-table buckets in 512Mi containers.
	if l.peakSize > 2000 && len(l.users) < l.peakSize/4 {
		fresh := make(map[string]rateWindow, len(l.users))
		for k, win := range l.users {
			fresh[k] = win
		}
		l.users = fresh
		l.peakSize = len(l.users)
	}
}

func (l *userRateLimiter) Allow(key string) bool {
	if l == nil || l.limit < 0 {
		return true
	}
	if l.limit == 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.users == nil {
		l.users = make(map[string]rateWindow)
	}
	window := l.window
	if window <= 0 {
		window = time.Minute
	}

	swept := false
	if len(l.users) > 2000 && (len(l.users) >= maxRateLimiterEntries || now.Sub(l.lastSweep) >= time.Second) {
		l.purgeExpiredLocked(now)
		swept = true
	}

	w, ok := l.users[key]
	if !ok || !now.Before(w.reset) {
		if !ok && len(l.users) >= maxRateLimiterEntries {
			if !swept {
				l.purgeExpiredLocked(now)
			}
			// Fail closed for unseen keys while saturated rather than O(N log N) sorting under lock
			// or evicting active rate-limited entries before their window expires.
			if len(l.users) >= maxRateLimiterEntries {
				return false
			}
		}
		l.users[key] = rateWindow{count: 1, reset: now.Add(window)}
		if len(l.users) > l.peakSize {
			l.peakSize = len(l.users)
		}
		return true
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	l.users[key] = w
	return true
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
	if ip.IsPrivate() ||
		ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() ||
		(cgnatCIDR != nil && cgnatCIDR.Contains(ip)) {
		return true
	}
	for _, n := range extraReservedCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func isTrustedProxyRemoteAddr(remoteAddr string) bool {
	if strings.TrimSpace(os.Getenv("K_SERVICE")) != "" {
		return true
	}
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || (cgnatCIDR != nil && cgnatCIDR.Contains(ip)) {
		return true
	}
	// Allow Go net/http/httptest default RemoteAddr ("192.0.2.1:1234") only in unit tests.
	return allowTestClientIP && httpTestClientIP != nil && ip.Equal(httpTestClientIP)
}

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	// Walk X-Forwarded-For right-to-left only when the immediate peer is a trusted proxy
	// (Cloud Run / GFE / private ingress), preventing direct-client XFF spoofing and
	// avoiding full header joining/splitting allocations on oversized headers.
	if isTrustedProxyRemoteAddr(r.RemoteAddr) {
		if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
			var fallback string
			hops := 0
			for vi := len(vals) - 1; vi >= 0 && hops < maxXFFHops; vi-- {
				rem := strings.TrimSpace(vals[vi])
				if rem == "" {
					continue
				}
				for hops < maxXFFHops {
					var raw string
					if idx := strings.LastIndexByte(rem, ','); idx >= 0 {
						raw = strings.TrimSpace(rem[idx+1:])
						rem = rem[:idx]
					} else {
						raw = strings.TrimSpace(rem)
						rem = ""
					}
					hops++
					ip := net.ParseIP(raw)
					if ip != nil && !ip.IsUnspecified() {
						if fallback == "" {
							fallback = normalizeClientIP(ip)
						}
						if !isNonPublicClientIP(ip) {
							return normalizeClientIP(ip)
						}
					}
					if rem == "" {
						break
					}
				}
			}
			if fallback != "" {
				return fallback
			}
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
