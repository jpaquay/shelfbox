package api

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestRevocationWatermarkOverflowAndFailClosedR35(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-r35",
		SessionSecret:     "dummy-session-secret-placeholder-0123456789",
	}, store, nil, nil, nil)

	const uid = "uid-r35-max"
	uCtx := db.WithUserID(context.Background(), uid)
	if err := store.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(math.MaxInt64, 10)); err != nil {
		t.Fatalf("SetSetting max: %v", err)
	}

	// Concurrent logouts against a MaxInt64 watermark must clamp at MaxInt64 and never wrap negative.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
				WithContext(auth.WithUser(context.Background(), &auth.User{UID: uid, EmailVerified: true}))
			rec := httptest.NewRecorder()
			srv.handleAuthLogout(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("handleAuthLogout status = %d, want 200", rec.Code)
			}
		}()
	}
	wg.Wait()

	raw, err := store.GetSetting(uCtx, settingSessionRevokedAfter)
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if raw != strconv.FormatInt(math.MaxInt64, 10) {
		t.Fatalf("revokedAfter = %q, want %d", raw, math.MaxInt64)
	}

	// Negative / wrapped revocation watermarks must fail closed.
	for _, neg := range []string{"-1", strconv.FormatInt(math.MinInt64, 10)} {
		negUID := "uid-r35-neg-" + neg
		if err := store.SetSetting(db.WithUserID(context.Background(), negUID), settingSessionRevokedAfter, neg); err != nil {
			t.Fatalf("SetSetting(%s): %v", neg, err)
		}
		srv.invalidateRevocationCache(negUID)
		if _, err := srv.getSessionRevokedAfter(context.Background(), negUID); err == nil {
			t.Fatalf("expected error for corrupt negative watermark %q", neg)
		}
		if !srv.isSessionRevoked(context.Background(), negUID, 12345) {
			t.Fatalf("expected isSessionRevoked fail-closed for %q", neg)
		}
		if !srv.isIDTokenRevoked(context.Background(), &auth.User{UID: negUID, IssuedAt: 100}) {
			t.Fatalf("expected isIDTokenRevoked fail-closed for %q", neg)
		}
	}

	// IssuedAt near math.MaxInt64 must saturate rather than wrap negative.
	const satUID = "uid-r35-sat"
	if err := store.SetSetting(db.WithUserID(context.Background(), satUID), settingSessionRevokedAfter, "1000"); err != nil {
		t.Fatalf("SetSetting sat: %v", err)
	}
	srv.invalidateRevocationCache(satUID)
	if srv.isIDTokenRevoked(context.Background(), &auth.User{UID: satUID, IssuedAt: math.MaxInt64}) {
		t.Fatalf("expected saturated MaxInt64 IssuedAt not to wrap below watermark")
	}
}

func TestHandleReadyzNilGuardsR35(t *testing.T) {
	var nilSrv *Server
	rec := httptest.NewRecorder()
	nilSrv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil Server readyz = %d, want 503", rec.Code)
	}

	emptySrv := &Server{}
	rec2 := httptest.NewRecorder()
	emptySrv.handleReadyz(rec2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil Store readyz = %d, want 503", rec2.Code)
	}
}
