package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestAcceptsGzipQValueValidationR49(t *testing.T) {
	tests := []struct {
		header string
		want   bool
	}{
		{"gzip", true},
		{"br, gzip;q=0.8", true},
		{"gzip;q=1.0", true},
		{"gzip;q=0", false},
		{"gzip;q=0.0", false},
		{"gzip;q=-0.5", false},
		{"gzip;q=NaN", false},
		{"gzip;q=Inf", false},
		{"gzip;q=-Inf", false},
		{"gzip;q=1.5", false},
		{"gzip;q=invalid", false},
		{"gzip;q=invalid, gzip", true},
		{"gzip;q=0.8, gzip;q=0", false},
		{"gzip;q=0, gzip;q=0.8", false},
		{"", false},
		{"br, deflate", false},
	}
	for _, tc := range tests {
		if got := acceptsGzip(tc.header); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestSanitizeOriginPatternsBareHostAndNilGuardR49(t *testing.T) {
	raw := []string{
		"app.example.com",
		"localhost:8080",
		"[::1]:8080",
		"app.example.com%20evil.example",
		"app.example.com:notaport",
		"app.example.com:0",
		"app.example.com:70000",
		"evil.example<script>",
		"evil.example\u0085x",
		"evil.example|other",
		"evil.example{x}",
		"evil.example(1)",
	}
	got := sanitizeOriginPatterns("https://shelfbox.example.com", raw)
	want := []string{
		"shelfbox.example.com",
		"app.example.com",
		"localhost:8080",
		"[::1]:8080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sanitizeOriginPatterns = %#v, want %#v", got, want)
	}

	var nilSrv *Server
	if nilSrv.isTrustedOrigin(httptest.NewRequest(http.MethodPost, "/api/items", nil)) {
		t.Fatal("nil Server must fail closed in isTrustedOrigin")
	}
	srv := &Server{Cfg: config.Config{AuthMode: "firebase", PublicBaseURL: "https://shelfbox.example.com"}}
	if srv.isTrustedOrigin(nil) {
		t.Fatal("nil request must fail closed in isTrustedOrigin")
	}
}

func TestDecodeJSONPreservesMaxBytesErrorOnTrailingDataR49(t *testing.T) {
	payload := `{"title":"Book R49"}` + strings.Repeat(" ", (512<<10)+64)
	req := httptest.NewRequest(http.MethodPost, "/api/items", bytes.NewBufferString(payload))
	var dst struct {
		Title string `json:"title"`
	}
	err := decodeJSON(req, &dst)
	var maxErr *http.MaxBytesError
	if !errors.As(err, &maxErr) {
		t.Fatalf("expected *http.MaxBytesError on oversized trailing JSON, got %T: %v", err, err)
	}
}

func TestClientIPFromRequestOversizedXFFZeroJoinRaceR49(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.RemoteAddr = "127.0.0.1:4321"
	for i := 0; i < 64; i++ {
		req.Header.Add("X-Forwarded-For", "10.0.0.1")
	}
	req.Header.Add("X-Forwarded-For", "   ")
	req.Header.Add("X-Forwarded-For", "198.51.100.44, 10.0.0.2, 100.64.0.9")

	if got := clientIPFromRequest(req); got != "198.51.100.44" {
		t.Fatalf("clientIPFromRequest = %q, want 198.51.100.44", got)
	}

	// Oversized single line with many leading commas must still resolve rightmost public IP cleanly.
	req2 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req2.RemoteAddr = "127.0.0.1:4321"
	req2.Header.Set("X-Forwarded-For", strings.Repeat(",", 4096)+"203.0.113.21, 10.0.0.3")
	if got := clientIPFromRequest(req2); got != "203.0.113.21" {
		t.Fatalf("clientIPFromRequest comma-flood = %q, want 203.0.113.21", got)
	}

	lim := newUserRateLimiter(50, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				ip := clientIPFromRequest(req)
				_ = lim.Allow("ip:" + ip)
				_ = clientIPFromRequest(req2)
			}
		}()
	}
	wg.Wait()
}

type r49FailSetStore struct {
	db.Store
	failSet atomic.Bool
	getHits atomic.Int32
}

func (s *r49FailSetStore) GetSetting(ctx context.Context, key string) (string, error) {
	if key == settingSessionRevokedAfter {
		s.getHits.Add(1)
	}
	return s.Store.GetSetting(ctx, key)
}

func (s *r49FailSetStore) SetSetting(ctx context.Context, key, value string) error {
	if key == settingSessionRevokedAfter && s.failSet.Load() {
		return errors.New("simulated write failure")
	}
	return s.Store.SetSetting(ctx, key, value)
}

func TestHandleAuthLogoutInvalidatesCacheOnSetFailureR49(t *testing.T) {
	base := openTestAPIStore(t)
	st := &r49FailSetStore{Store: base}
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-r49",
		SessionSecret:     "dummy-key-r49-session-secret-0123456789",
	}, st, nil, nil, nil)

	const uid = "uid-r49-logout"
	// Prime revocation cache.
	if _, err := srv.getSessionRevokedAfter(context.Background(), uid); err != nil {
		t.Fatalf("prime getSessionRevokedAfter: %v", err)
	}
	before := st.getHits.Load()

	st.failSet.Store(true)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
		WithContext(auth.WithUser(context.Background(), &auth.User{UID: uid, EmailVerified: true}))
	rec := httptest.NewRecorder()
	srv.handleAuthLogout(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("handleAuthLogout status = %d, want 503", rec.Code)
	}

	// Cache must be invalidated so the next lookup hits the store instead of trusting stale entry.
	if _, err := srv.getSessionRevokedAfter(context.Background(), uid); err != nil {
		t.Fatalf("post-failure getSessionRevokedAfter: %v", err)
	}
	if st.getHits.Load() <= before {
		t.Fatalf("expected cache invalidation after SetSetting failure (before=%d after=%d)", before, st.getHits.Load())
	}
}
