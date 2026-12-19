package api

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type rateWindow struct {
	count int
	reset time.Time
}

// userRateLimiter enforces fixed-window quotas keyed by user ID, IP, or global circuit breaker key.
type userRateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	users  map[string]rateWindow
}

func newUserRateLimiter(limit int, window time.Duration) *userRateLimiter {
	return &userRateLimiter{
		limit:  limit,
		window: window,
		users:  make(map[string]rateWindow),
	}
}

func (l *userRateLimiter) Allow(key string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.users) > 2000 {
		for k, win := range l.users {
			if now.After(win.reset) {
				delete(l.users, k)
			}
		}
	}

	w, ok := l.users[key]
	if !ok || now.After(w.reset) {
		l.users[key] = rateWindow{count: 1, reset: now.Add(l.window)}
		return true
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	l.users[key] = w
	return true
}

func clientIPFromRequest(r *http.Request) string {
	// Walk X-Forwarded-For right-to-left to pick the rightmost valid non-private IP
	// appended by trusted proxies (Cloud Run / GFE / Ingress), preventing client XFF spoofing.
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		var fallback string
		for i := len(parts) - 1; i >= 0; i-- {
			raw := strings.TrimSpace(parts[i])
			ip := net.ParseIP(raw)
			if ip == nil {
				continue
			}
			if fallback == "" {
				fallback = ip.String()
			}
			if !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				return ip.String()
			}
		}
		if fallback != "" {
			return fallback
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
