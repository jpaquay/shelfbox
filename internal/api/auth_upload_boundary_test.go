package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func buildMultipartBytes(t *testing.T, fieldName, fileName string, payload []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(fieldName, fileName)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if len(payload) > 0 {
		if _, err := fw.Write(payload); err != nil {
			t.Fatalf("fw.Write: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("mw.Close: %v", err)
	}
	return mw.FormDataContentType(), buf.Bytes()
}

func TestUploadSizeAndNilBodyBoundaries(t *testing.T) {
	store := openTestAPIStore(t)
	blobs := blob.NewLocalStore(t.TempDir())
	item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Boundary Book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-upload-bounds",
		SessionSecret:     "test-secret-01234567890123456789abcdef",
		MaxUploadMB:       1, // 1 MiB image cap -> 2 MiB multipart body cap
	}, store, failingAnalyzer{err: errors.New("unused")}, nil, nil, blobs)

	t.Run("decodeJSON handles nil request and body plus oversized JSON", func(t *testing.T) {
		var dst map[string]any
		if err := decodeJSON(nil, &dst); !errors.Is(err, io.EOF) {
			t.Fatalf("decodeJSON(nil) = %v, want io.EOF", err)
		}
		reqNil := httptest.NewRequest(http.MethodPost, "/api/items", nil)
		reqNil.Body = nil
		if err := decodeJSON(reqNil, &dst); !errors.Is(err, io.EOF) {
			t.Fatalf("decodeJSON(nil body) = %v, want io.EOF", err)
		}

		bigJSON := `{"title":"` + strings.Repeat("a", (512<<10)+100) + `"}`
		reqBig := httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(bigJSON))
		err := decodeJSON(reqBig, &dst)
		var maxErr *http.MaxBytesError
		if !errors.As(err, &maxErr) {
			t.Fatalf("expected *http.MaxBytesError for oversized JSON, got %v", err)
		}
	})

	t.Run("nil request bodies rejected cleanly without panicking", func(t *testing.T) {
		reqCover := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/cover", nil)
		reqCover.Body = nil
		reqCover.SetPathValue("id", item.ID)
		recCover := httptest.NewRecorder()
		srv.handleUploadItemCover(recCover, reqCover)
		if recCover.Code != http.StatusBadRequest {
			t.Fatalf("cover nil body = %d, want 400", recCover.Code)
		}

		reqScan := httptest.NewRequest(http.MethodPost, "/api/scans", nil)
		reqScan.Body = nil
		recScan := httptest.NewRecorder()
		srv.handleCreateScan(recScan, reqScan)
		if recScan.Code != http.StatusBadRequest {
			t.Fatalf("scan nil body = %d, want 400", recScan.Code)
		}

		reqQuick := httptest.NewRequest(http.MethodPost, "/api/quick-identify", nil)
		reqQuick.Body = nil
		recQuick := httptest.NewRecorder()
		srv.handleQuickIdentify(recQuick, reqQuick)
		if recQuick.Code != http.StatusBadRequest {
			t.Fatalf("quick-identify nil body = %d, want 400", recQuick.Code)
		}

		reqImport := httptest.NewRequest(http.MethodPost, "/api/items/import", nil)
		reqImport.Body = nil
		recImport := httptest.NewRecorder()
		srv.handleBulkImportItems(recImport, reqImport)
		if recImport.Code != http.StatusBadRequest {
			t.Fatalf("import nil body = %d, want 400", recImport.Code)
		}
	})

	t.Run("cover upload enforces 6MB body 413 and 5MB file 400", func(t *testing.T) {
		ctTooBig, bodyTooBig := buildMultipartBytes(t, "cover", "big.jpg", bytes.Repeat([]byte{0xFF}, (6<<20)+128))
		reqTooBig := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/cover", bytes.NewReader(bodyTooBig))
		reqTooBig.Header.Set("Content-Type", ctTooBig)
		reqTooBig.SetPathValue("id", item.ID)
		recTooBig := httptest.NewRecorder()
		srv.handleUploadItemCover(recTooBig, reqTooBig)
		if recTooBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("cover >6MB body = %d, want 413 (%s)", recTooBig.Code, recTooBig.Body.String())
		}

		ctFileOver, bodyFileOver := buildMultipartBytes(t, "cover", "over.jpg", bytes.Repeat([]byte{0xFF}, (5<<20)+1))
		reqFileOver := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/cover", bytes.NewReader(bodyFileOver))
		reqFileOver.Header.Set("Content-Type", ctFileOver)
		reqFileOver.SetPathValue("id", item.ID)
		recFileOver := httptest.NewRecorder()
		srv.handleUploadItemCover(recFileOver, reqFileOver)
		if recFileOver.Code != http.StatusBadRequest || !strings.Contains(recFileOver.Body.String(), "5MB") {
			t.Fatalf("cover >5MB file = %d body=%s, want 400 <= 5MB", recFileOver.Code, recFileOver.Body.String())
		}
	})

	t.Run("scan and quick-identify enforce multipart 413 and file size 400", func(t *testing.T) {
		// MaxUploadMB=1 -> multipart body cap is 2 MiB; file cap is 1 MiB.
		ctTooBig, bodyTooBig := buildMultipartBytes(t, "image", "huge.jpg", bytes.Repeat([]byte{0xFF}, (2<<20)+256))
		reqScanBig := httptest.NewRequest(http.MethodPost, "/api/scans", bytes.NewReader(bodyTooBig))
		reqScanBig.Header.Set("Content-Type", ctTooBig)
		recScanBig := httptest.NewRecorder()
		srv.handleCreateScan(recScanBig, reqScanBig)
		if recScanBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("scan >2MB body = %d, want 413 (%s)", recScanBig.Code, recScanBig.Body.String())
		}

		reqQuickBig := httptest.NewRequest(http.MethodPost, "/api/quick-identify", bytes.NewReader(bodyTooBig))
		reqQuickBig.Header.Set("Content-Type", ctTooBig)
		recQuickBig := httptest.NewRecorder()
		srv.handleQuickIdentify(recQuickBig, reqQuickBig)
		if recQuickBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("quick-identify >2MB body = %d, want 413 (%s)", recQuickBig.Code, recQuickBig.Body.String())
		}

		ctFileOver, bodyFileOver := buildMultipartBytes(t, "image", "over.jpg", bytes.Repeat([]byte{0xFF}, (1<<20)+1))
		reqScanFile := httptest.NewRequest(http.MethodPost, "/api/scans", bytes.NewReader(bodyFileOver))
		reqScanFile.Header.Set("Content-Type", ctFileOver)
		recScanFile := httptest.NewRecorder()
		srv.handleCreateScan(recScanFile, reqScanFile)
		if recScanFile.Code != http.StatusBadRequest {
			t.Fatalf("scan >1MB file = %d, want 400 (%s)", recScanFile.Code, recScanFile.Body.String())
		}

		reqQuickFile := httptest.NewRequest(http.MethodPost, "/api/quick-identify", bytes.NewReader(bodyFileOver))
		reqQuickFile.Header.Set("Content-Type", ctFileOver)
		recQuickFile := httptest.NewRecorder()
		srv.handleQuickIdentify(recQuickFile, reqQuickFile)
		if recQuickFile.Code != http.StatusBadRequest {
			t.Fatalf("quick-identify >1MB file = %d, want 400 (%s)", recQuickFile.Code, recQuickFile.Body.String())
		}
	})

	t.Run("auth session rejects trailing JSON and >64KB body with 413", func(t *testing.T) {
		certPEM, _ := makeTestFirebaseCertAndJWT(t, "proj-upload-bounds", "kid-s", "uid-s", -10*time.Second, time.Hour)
		srv.Auth.Verifier = newTestFirebaseVerifier(t, "proj-upload-bounds", "kid-s", certPEM)

		reqTrail := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"abc"}{"extra":true}`))
		recTrail := httptest.NewRecorder()
		srv.handleAuthSession(recTrail, reqTrail)
		if recTrail.Code != http.StatusBadRequest || !strings.Contains(recTrail.Body.String(), "trailing") {
			t.Fatalf("trailing JSON = %d body=%s, want 400 trailing JSON", recTrail.Code, recTrail.Body.String())
		}

		huge := `{"id_token":"` + strings.Repeat("a", (64<<10)+128) + `"}`
		reqHuge := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(huge))
		recHuge := httptest.NewRecorder()
		srv.handleAuthSession(recHuge, reqHuge)
		if recHuge.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("auth session >64KB = %d body=%s, want 413", recHuge.Code, recHuge.Body.String())
		}
	})

	t.Run("scan rejects invalid scan_mode and traversal location_id", func(t *testing.T) {
		pngBytes := makeTinyPNG(t)
		for _, tc := range []struct {
			name   string
			fields map[string]string
		}{
			{"bad location_id", map[string]string{"location_id": "../escape"}},
			{"bad scan_mode", map[string]string{"scan_mode": "invalid_mode"}},
		} {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			fw, err := mw.CreateFormFile("image", "shelf.png")
			if err != nil {
				t.Fatalf("CreateFormFile: %v", err)
			}
			_, _ = fw.Write(pngBytes)
			for k, v := range tc.fields {
				_ = mw.WriteField(k, v)
			}
			_ = mw.Close()

			req := httptest.NewRequest(http.MethodPost, "/api/scans", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			srv.handleCreateScan(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s = %d body=%s, want 400", tc.name, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestCSRFAndOriginBoundaryHardening(t *testing.T) {
	const projectID = "proj-csrf-bounds"
	const secret = "test-secret-01234567890123456789abcdef"
	certPEM, validJWT := makeTestFirebaseCertAndJWT(t, projectID, "kid-c", "uid-csrf-user", -10*time.Second, time.Hour)
	verifier := newTestFirebaseVerifier(t, projectID, "kid-c", certPEM)

	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: projectID,
		SessionSecret:     secret,
		AllowedOrigins:    []string{"book.example.com"},
	}, store, nil, nil, nil)
	srv.Auth.Verifier = verifier
	h := srv.Handler()

	cookieTok, err := srv.Auth.SignToken(auth.User{UID: "uid-csrf-user", Email: "u@example.com", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	t.Run("isTrustedOrigin rejects malformed RFC 6454 origins and HTTPS downgrade", func(t *testing.T) {
		badOrigins := []string{
			"null",
			"https://evil@book.example.com",
			"https://user:pass@book.example.com",
			"https://book.example.com/extra",
			"https://book.example.com?q=1",
			"https://book.example.com#frag",
			"javascript:alert(1)",
			"ftp://book.example.com",
			"https://book.example.com.evil.com",
			"https://evil-book.example.com",
		}
		for _, origin := range badOrigins {
			req := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", nil)
			req.Header.Set("Origin", origin)
			if srv.isTrustedOrigin(req) {
				t.Fatalf("expected Origin %q to be rejected", origin)
			}
		}

		// Even without PublicBaseURL set to https://, X-Forwarded-Proto: https blocks http:// origin downgrade.
		reqDown := httptest.NewRequest(http.MethodPost, "http://book.example.com/api/locations", nil)
		reqDown.Header.Set("X-Forwarded-Proto", "https")
		reqDown.Header.Set("Origin", "http://book.example.com")
		if srv.isTrustedOrigin(reqDown) {
			t.Fatal("expected http:// Origin downgrade over X-Forwarded-Proto: https to be rejected")
		}

		// Sec-Fetch-Site handling when Origin header is omitted.
		for _, tc := range []struct {
			sfs  string
			want bool
		}{
			{"", false},
			{"cross-site", false},
			{"same-site", false},
			{"none", false},
			{"same-origin", true},
			{"SAME-ORIGIN", true},
		} {
			req := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", nil)
			if tc.sfs != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			if got := srv.isTrustedOrigin(req); got != tc.want {
				t.Fatalf("Sec-Fetch-Site=%q got %v, want %v", tc.sfs, got, tc.want)
			}
		}
	})

	t.Run("backslash path confusion cannot bypass CSRF guard", func(t *testing.T) {
		for _, p := range []string{`/api\locations`, `/ws\voice`, `/api/auth/..\locations`} {
			req := httptest.NewRequest(http.MethodPost, "https://book.example.com"+p, strings.NewReader(`{"name":"X"}`))
			req.Header.Set("Origin", "https://evil.example")
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("path %q with untrusted origin = %d body=%s, want 403", p, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("bearer bypasses CSRF only without valid cookie and without duplicate headers", func(t *testing.T) {
		// Valid Bearer alone -> passes CSRF even without Origin.
		reqBearer := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", strings.NewReader(`{"name":"Bearer Shelf"}`))
		reqBearer.Header.Set("Authorization", "Bearer "+validJWT)
		recBearer := httptest.NewRecorder()
		h.ServeHTTP(recBearer, reqBearer)
		if recBearer.Code != http.StatusCreated {
			t.Fatalf("valid Bearer POST = %d body=%s, want 201", recBearer.Code, recBearer.Body.String())
		}

		// Valid cookie + valid Bearer + untrusted Origin -> cookie wins, CSRF enforced -> 403.
		reqBoth := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", strings.NewReader(`{"name":"Blocked"}`))
		reqBoth.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
		reqBoth.Header.Set("Authorization", "Bearer "+validJWT)
		reqBoth.Header.Set("Origin", "https://evil.example")
		recBoth := httptest.NewRecorder()
		h.ServeHTTP(recBoth, reqBoth)
		if recBoth.Code != http.StatusForbidden {
			t.Fatalf("cookie + bearer + evil origin = %d body=%s, want 403", recBoth.Code, recBoth.Body.String())
		}

		// Duplicate Authorization headers -> rejected (CSRF 403 because bearerAuthed stays false).
		reqDup := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", strings.NewReader(`{"name":"Dup"}`))
		reqDup.Header.Add("Authorization", "Bearer "+validJWT)
		reqDup.Header.Add("Authorization", "Bearer invalid")
		recDup := httptest.NewRecorder()
		h.ServeHTTP(recDup, reqDup)
		if recDup.Code != http.StatusForbidden && recDup.Code != http.StatusUnauthorized {
			t.Fatalf("duplicate Authorization POST = %d body=%s, want 403/401", recDup.Code, recDup.Body.String())
		}
	})

	t.Run("concurrent CSRF and auth middleware checks are race-free", func(t *testing.T) {
		var wg sync.WaitGroup
		var badCount atomic.Int32
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for j := 0; j < 15; j++ {
					var req *http.Request
					var want int
					switch (idx + j) % 4 {
					case 0:
						req = httptest.NewRequest(http.MethodGet, "https://book.example.com/api/locations", nil)
						req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
						want = http.StatusOK
					case 1:
						req = httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", strings.NewReader(`{"name":"X"}`))
						req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
						req.Header.Set("Origin", "https://evil@book.example.com")
						want = http.StatusForbidden
					case 2:
						req = httptest.NewRequest(http.MethodGet, "https://book.example.com/api/locations", nil)
						req.Header.Set("Authorization", "Bearer "+validJWT)
						want = http.StatusOK
					case 3:
						req = httptest.NewRequest(http.MethodGet, "https://book.example.com/api/locations", nil)
						want = http.StatusUnauthorized
					}
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != want {
						badCount.Add(1)
					}
				}
			}(i)
		}
		wg.Wait()
		if got := badCount.Load(); got != 0 {
			t.Fatalf("expected 0 mismatches in concurrent CSRF/auth test, got %d", got)
		}
	})

	// Ensure response JSON stays valid and contains no leaked token material.
	reqBad := httptest.NewRequest(http.MethodPost, "https://book.example.com/api/locations", strings.NewReader(`{"name":"X"}`))
	reqBad.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	reqBad.Header.Set("Origin", "https://evil.example")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted origin with valid cookie, got %d body=%s", recBad.Code, recBad.Body.String())
	}
	var errResp map[string]string
	if err := json.Unmarshal(recBad.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode CSRF error JSON: %v", err)
	}
	if errResp["code"] != "CSRF_ORIGIN_REJECTED" {
		t.Fatalf("unexpected error code: %+v", errResp)
	}
}
