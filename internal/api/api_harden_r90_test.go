package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func makeDummyKeyR90(suffix string) string {
	const prefix = "AI" + "za"
	base := strings.Repeat("8", 35)
	if len(suffix) >= len(base) {
		return prefix + suffix[:len(base)]
	}
	return prefix + base[:len(base)-len(suffix)] + suffix
}

type blockingDailyQuotaStoreR90 struct {
	db.Store
	calls    atomic.Int32
	enterCh  chan struct{}
	release  chan struct{}
	onceOpen sync.Once
}

func (s *blockingDailyQuotaStoreR90) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	return 1, true, nil
}

func (s *blockingDailyQuotaStoreR90) ReserveGlobalDailyCap(ctx context.Context, key, day string, limit int) (bool, error) {
	s.calls.Add(1)
	if s.enterCh != nil {
		select {
		case s.enterCh <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	return true, nil
}

func TestReserveSummaryQuotaNoConcurrentDoubleBurnR90(t *testing.T) {
	base := openTestAPIStore(t)
	store := &blockingDailyQuotaStoreR90{
		Store:   base,
		enterCh: make(chan struct{}, 16),
		release: make(chan struct{}),
	}
	enricher := &enrich.Service{Store: store}
	cfg := config.Config{
		AuthMode:             "firebase",
		SessionSecret:        strings.Repeat("r", 32),
		StorageBackend:       "firestore",
		KeyEncryptionSecret:  strings.Repeat("p", 32),
		AllowServerGeminiKey: true,
		GeminiAPIKey:         makeDummyKeyR90("sum90"),
		SummaryModel:         "gemini-3.5-flash-lite",
		ServerDailyEnrichCap: 5,
	}
	srv := NewServer(cfg, store, nil, enricher, nil)
	srv.SummaryLimiter = newUserRateLimiter(1, time.Hour)
	srv.DailySummaryLimiter = newUserRateLimiter(5, 24*time.Hour)

	const uid = "user-r90-same"
	userCtx := auth.WithUser(db.WithUserID(context.Background(), uid), &auth.User{
		UID:           uid,
		Email:         "user-r90-same@example.test",
		EmailVerified: true,
	})

	// 1. Same user with SummaryLimiter=1: 8 concurrent calls must invoke ReserveGlobalDailyCap
	// exactly once and burn exactly 1 global daily slot.
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				if key, _ := srv.Enrich.ResolveGemini(userCtx); key != "" {
					allowed.Add(1)
				}
			} else {
				if target, _ := srv.Enrich.ResolveGeminiTarget(userCtx); target.IsConfigured() {
					allowed.Add(1)
				}
			}
		}(i)
	}
	<-store.enterCh
	time.Sleep(25 * time.Millisecond)
	close(store.release)
	wg.Wait()

	if got := allowed.Load(); got != 1 {
		t.Fatalf("allowed same-user calls = %d, want 1", got)
	}
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("ReserveGlobalDailyCap calls = %d, want 1 (concurrent double-burn)", got)
	}
	if rem := srv.DailySummaryLimiter.Remaining("global:summary"); rem != 4 {
		t.Fatalf("DailySummaryLimiter remaining = %d, want 4", rem)
	}
	if rem := srv.SummaryLimiter.Remaining("summary:" + uid); rem != 0 {
		t.Fatalf("SummaryLimiter remaining = %d, want 0", rem)
	}
	srv.quotaMu.Lock()
	inDaily := srv.inFlightDaily["global:summary"]
	inUser := srv.inFlightSummary["summary:"+uid]
	srv.quotaMu.Unlock()
	if inDaily != 0 || inUser != 0 {
		t.Fatalf("expected in-flight counters drained, got daily=%d user=%d", inDaily, inUser)
	}

	// 2. Distinct users with DailySummaryLimiter=2: 8 concurrent calls must invoke
	// ReserveGlobalDailyCap exactly twice and never drain SummaryLimiter on denied users.
	store2 := &blockingDailyQuotaStoreR90{
		Store:   base,
		enterCh: make(chan struct{}, 16),
		release: make(chan struct{}),
	}
	enricher2 := &enrich.Service{Store: store2}
	srv2 := NewServer(cfg, store2, nil, enricher2, nil)
	srv2.SummaryLimiter = newUserRateLimiter(3, time.Hour)
	srv2.DailySummaryLimiter = newUserRateLimiter(2, 24*time.Hour)

	var allowed2 atomic.Int32
	var wg2 sync.WaitGroup
	var usedCount atomic.Int32
	userIDs := make([]string, 8)
	for i := 0; i < 8; i++ {
		uid2 := "user-r90-multi-" + string(rune('a'+i))
		userIDs[i] = uid2
		ctx2 := auth.WithUser(db.WithUserID(context.Background(), uid2), &auth.User{
			UID:           uid2,
			Email:         uid2 + "@example.test",
			EmailVerified: true,
		})
		wg2.Add(1)
		go func(idx int, c context.Context) {
			defer wg2.Done()
			if idx%2 == 0 {
				if key, _ := srv2.Enrich.ResolveGemini(c); key != "" {
					allowed2.Add(1)
				}
			} else {
				if target, _ := srv2.Enrich.ResolveGeminiTarget(c); target.IsConfigured() {
					allowed2.Add(1)
				}
			}
		}(i, ctx2)
	}
	<-store2.enterCh
	time.Sleep(25 * time.Millisecond)
	close(store2.release)
	wg2.Wait()

	if got := allowed2.Load(); got != 2 {
		t.Fatalf("allowed multi-user calls = %d, want 2", got)
	}
	if got := store2.calls.Load(); got != 2 {
		t.Fatalf("multi-user ReserveGlobalDailyCap calls = %d, want 2", got)
	}
	for _, uid2 := range userIDs {
		rem := srv2.SummaryLimiter.Remaining("summary:" + uid2)
		if rem == 2 {
			usedCount.Add(1)
		} else if rem != 3 {
			t.Fatalf("unexpected SummaryLimiter remaining for %s: %d", uid2, rem)
		}
	}
	if got := usedCount.Load(); got != 2 {
		t.Fatalf("users charged SummaryLimiter = %d, want 2", got)
	}
}

type roundTripFuncR90 func(*http.Request) (*http.Response, error)

func (f roundTripFuncR90) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHandleLookupCandidateAndConfirmCandidateRateLimitsR90(t *testing.T) {
	store := openTestAPIStore(t)
	var coverHits atomic.Int32
	var lookupHits atomic.Int32
	coverClient := &http.Client{
		Transport: roundTripFuncR90(func(r *http.Request) (*http.Response, error) {
			coverHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    r,
			}, nil
		}),
	}
	lookupClient := &http.Client{
		Transport: roundTripFuncR90(func(r *http.Request) (*http.Response, error) {
			lookupHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       http.NoBody,
				Request:    r,
			}, nil
		}),
	}

	enricher := &enrich.Service{
		Store:       store,
		CoverClient: coverClient,
		OpenLibrary: &enrich.OpenLibraryClient{
			BaseURL:    "https://openlibrary.example.test",
			HTTPClient: lookupClient,
		},
	}
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, enricher, nil)
	srv.LookupLimiter = newUserRateLimiter(1, time.Minute)
	srv.CoverFetchLimiter = newUserRateLimiter(0, time.Hour)

	sess, err := store.CreateScanSession(context.Background(), "scan.png", "image/png", 100, 100, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	sess, err = store.SaveScanResults(context.Background(), sess.ID, "reviewing", "", []db.ScanCandidateInput{
		{
			Position: 1,
			Title:    "Sample Novel",
			ISBN:     "9780140449136",
		},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	cid := sess.Candidates[0].ID

	// 1. First lookup succeeds; second is rate-limited with 429 RATE_LIMITED and does not hit upstream.
	req1 := httptest.NewRequest(http.MethodGet, "/api/scans/"+sess.ID+"/candidates/"+cid+"/lookup", nil)
	req1.RemoteAddr = "127.0.0.1:1234"
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first candidate lookup status = %d, want 200 (body=%s)", rec1.Code, rec1.Body.String())
	}
	hitsAfterFirst := lookupHits.Load()

	req2 := httptest.NewRequest(http.MethodGet, "/api/scans/"+sess.ID+"/candidates/"+cid+"/lookup", nil)
	req2.RemoteAddr = "127.0.0.1:1234"
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second candidate lookup status = %d, want 429 (body=%s)", rec2.Code, rec2.Body.String())
	}
	if lookupHits.Load() != hitsAfterFirst {
		t.Fatalf("rate-limited candidate lookup hit upstream %d extra times", lookupHits.Load()-hitsAfterFirst)
	}
	var errResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &errResp); err != nil || errResp.Code != "RATE_LIMITED" {
		t.Fatalf("expected RATE_LIMITED code, got %q (body=%s)", errResp.Code, rec2.Body.String())
	}

	// 2. Confirm candidate with CoverFetchLimiter=0 skips synchronous cover download.
	payload, _ := json.Marshal(map[string]any{
		"title":            "Sample Novel",
		"summary":          "A generic sample summary.",
		"cover_source_url": "https://covers.example.test/cover.jpg",
	})
	reqConfirm := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid+"/confirm", bytes.NewReader(payload))
	reqConfirm.Header.Set("Content-Type", "application/json")
	reqConfirm.RemoteAddr = "127.0.0.1:1234"
	recConfirm := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recConfirm, reqConfirm)
	if recConfirm.Code != http.StatusOK {
		t.Fatalf("confirm candidate status = %d, want 200 (body=%s)", recConfirm.Code, recConfirm.Body.String())
	}
	if got := coverHits.Load(); got != 0 {
		t.Fatalf("expected CoverFetchLimiter=0 to skip synchronous cover download, got %d hits", got)
	}
}

func TestHandleStaticMissingWebmanifestReturns404R90(t *testing.T) {
	store := openTestAPIStore(t)
	webFS := fstest.MapFS{
		"index.html":           &fstest.MapFile{Data: []byte("<!doctype html><html><body>ok</body></html>")},
		"manifest.webmanifest": &fstest.MapFile{Data: []byte(`{"name":"ShelfBox"}`)},
	}
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, webFS)

	req := httptest.NewRequest(http.MethodGet, "/missing.webmanifest", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /missing.webmanifest status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
}
