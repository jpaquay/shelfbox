package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
	_ "modernc.org/sqlite"
)

func buildBombPNG(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	raw := append([]byte(nil), buf.Bytes()...)
	binary.BigEndian.PutUint32(raw[16:20], w)
	binary.BigEndian.PutUint32(raw[20:24], h)
	binary.BigEndian.PutUint32(raw[29:33], crc32.ChecksumIEEE(raw[12:29]))
	return raw
}

func TestCoverURLCacheControlPrivateAndVersionedImmutable(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		AuthMode:       "none",
		StorageBackend: "sqlite",
		DataDir:        tmp,
		MaxUploadMB:    20,
		GeminiAPIKey:   "AI" + "zaSyTestKey12345678901234567890123456",
	}
	store, err := db.Open(context.Background(), filepath.Join(tmp, "shelf.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobs := blob.NewLocalStore(tmp)
	pngBytes := buildBombPNG(t, 1, 1)
	sum := sha256.Sum256(pngBytes)
	hash := hex.EncodeToString(sum[:])
	sharedName := hash + ".png"
	if err := blobs.Put(context.Background(), blob.KindSharedCovers, sharedName, pngBytes, "image/png"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Book", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := store.SetItemCover(context.Background(), item.ID, "shared:"+sharedName, "https://example.com/c.png"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	reloaded, err := store.GetItem(context.Background(), item.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	wantURL := "/api/items/" + item.ID + "/cover?v=" + hash[:12]
	if reloaded.CoverURL != wantURL {
		t.Fatalf("expected versioned CoverURL %q, got %q", wantURL, reloaded.CoverURL)
	}

	srv := NewServer(cfg, store, nil, nil, nil, blobs)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unversioned URL must be private, no-cache (never public, never stale immutable).
	rUnver, err := http.Get(ts.URL + "/api/items/" + item.ID + "/cover")
	if err != nil {
		t.Fatalf("GET unversioned: %v", err)
	}
	rUnver.Body.Close()
	if cc := rUnver.Header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("expected 'private, no-cache' without ?v=, got %q", cc)
	}

	// Mismatched ?v= must also be private, no-cache.
	rMismatch, err := http.Get(ts.URL + "/api/items/" + item.ID + "/cover?v=000000000000")
	if err != nil {
		t.Fatalf("GET mismatched ?v=: %v", err)
	}
	rMismatch.Body.Close()
	if cc := rMismatch.Header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("expected 'private, no-cache' on mismatched ?v=, got %q", cc)
	}

	// Versioned ?v=<hash12> URL returns private, max-age=31536000, immutable and ETag 304.
	rVer, err := http.Get(ts.URL + reloaded.CoverURL)
	if err != nil {
		t.Fatalf("GET versioned: %v", err)
	}
	etag := rVer.Header.Get("ETag")
	cc := rVer.Header.Get("Cache-Control")
	rVer.Body.Close()
	if cc != "private, max-age=31536000, immutable" || etag != `"`+hash+`"` {
		t.Fatalf("unexpected versioned headers: Cache-Control=%q ETag=%q", cc, etag)
	}

	req304, _ := http.NewRequest(http.MethodGet, ts.URL+reloaded.CoverURL, nil)
	req304.Header.Set("If-None-Match", etag)
	r304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatalf("304 request: %v", err)
	}
	r304.Body.Close()
	if r304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", r304.StatusCode)
	}
}

func TestHandlersRejectImageDecompressionBombsAndStreamScanETag(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		AuthMode:             "none",
		StorageBackend:       "sqlite",
		DataDir:              tmp,
		MaxUploadMB:          20,
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "AI" + "zaSyTestKey12345678901234567890123456",
	}
	store, err := db.Open(context.Background(), filepath.Join(tmp, "bomb.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobs := blob.NewLocalStore(tmp)
	analyzer := &vision.GeminiAnalyzer{} // must never be invoked for bombs
	srv := NewServer(cfg, store, analyzer, nil, nil, blobs)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	bomb := buildBombPNG(t, 12000, 12000)

	postMultipart := func(path string, extraFields map[string]string) *http.Response {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for k, v := range extraFields {
			_ = mw.WriteField(k, v)
		}
		fw, _ := mw.CreateFormFile("image", "bomb.png")
		_, _ = fw.Write(bomb)
		_ = mw.Close()
		res, err := http.Post(ts.URL+path, mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return res
	}

	// Even with client-supplied width=100&height=100, POST /api/scans must reject the bomb.
	rScan := postMultipart("/api/scans", map[string]string{"width": "100", "height": "100"})
	rScan.Body.Close()
	if rScan.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bomb on /api/scans, got %d", rScan.StatusCode)
	}

	// POST /api/quick-identify must also reject before invoking vision.
	rQuick := postMultipart("/api/quick-identify", nil)
	rQuick.Body.Close()
	if rQuick.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bomb on /api/quick-identify, got %d", rQuick.StatusCode)
	}

	// Verify scan image streaming returns ETag and honors If-None-Match 304.
	validPNG := buildBombPNG(t, 1, 1)
	sess, err := store.CreateScanSession(context.Background(), "scan1.png", "image/png", 1, 1, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if err := blobs.Put(context.Background(), blob.KindScans, "scan1.png", validPNG, "image/png"); err != nil {
		t.Fatalf("Put scan: %v", err)
	}
	g1, err := http.Get(ts.URL + "/api/scans/" + sess.ID + "/image")
	if err != nil {
		t.Fatalf("GET scan image: %v", err)
	}
	etag := g1.Header.Get("ETag")
	g1.Body.Close()
	if g1.StatusCode != http.StatusOK || etag == "" {
		t.Fatalf("expected 200 + ETag on scan image, got status=%d etag=%q", g1.StatusCode, etag)
	}

	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/scans/"+sess.ID+"/image", nil)
	req304.Header.Set("If-None-Match", etag)
	g304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatalf("GET scan image 304: %v", err)
	}
	g304.Body.Close()
	if g304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on scan image If-None-Match, got %d", g304.StatusCode)
	}
}

func TestBackupDBStripsGeminiAPIKeyAndEnrichMissingCaps(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		AuthMode:                "none",
		StorageBackend:          "sqlite",
		DataDir:                 tmp,
		MaxUploadMB:             20,
		EnrichMissingBatchLimit: 3,
		ServerDailyEnrichCap:    2,
	}
	store, err := db.Open(context.Background(), filepath.Join(tmp, "backup.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	if err := store.SetSetting(context.Background(), settingGeminiKey, "AI"+"zaSySecretValueNotForBackup"); err != nil {
		t.Fatalf("SetSetting key: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Book", ItemType: "book"}); err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
	}

	enr := enrich.NewService(store, filepath.Join(tmp, "covers"), "", "")
	srv := NewServer(cfg, store, nil, enr, nil, blob.NewLocalStore(tmp))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Exported SQLite backup must not contain gemini_api_key.
	bRes, err := http.Get(ts.URL + "/api/backup/db")
	if err != nil || bRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/backup/db failed: err=%v res=%v", err, bRes)
	}
	backupBytes, _ := io.ReadAll(bRes.Body)
	bRes.Body.Close()

	bkFile := filepath.Join(tmp, "downloaded.db")
	if err := os.WriteFile(bkFile, backupBytes, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	bkDB, err := sql.Open("sqlite", bkFile)
	if err != nil {
		t.Fatalf("sql.Open backup: %v", err)
	}
	defer bkDB.Close()
	var cnt int
	if err := bkDB.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingGeminiKey).Scan(&cnt); err != nil {
		t.Fatalf("query backup settings: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("expected gemini_api_key stripped from backup DB, found %d rows", cnt)
	}

	// 2. With BYOK key set, POST /api/enrich/missing uses EnrichMissingBatchLimit (3) without server daily cap.
	eByok, err := http.Post(ts.URL+"/api/enrich/missing", "application/json", nil)
	if err != nil || eByok.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on BYOK enrich/missing, got err=%v res=%v", err, eByok)
	}
	var outByok struct {
		Queued int  `json:"queued"`
		Capped bool `json:"capped"`
	}
	_ = json.NewDecoder(eByok.Body).Decode(&outByok)
	eByok.Body.Close()
	if outByok.Queued != 3 || !outByok.Capped {
		t.Fatalf("expected BYOK queued=3 capped=true, got %+v", outByok)
	}

	// 3. Without BYOK key, POST /api/enrich/missing respects ServerDailyEnrichCap (2) then returns 429.
	_ = store.SetSetting(context.Background(), settingGeminiKey, "")
	e1, err := http.Post(ts.URL+"/api/enrich/missing", "application/json", nil)
	if err != nil || e1.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on first server enrich/missing, got err=%v res=%v", err, e1)
	}
	var out1 struct {
		Queued int  `json:"queued"`
		Capped bool `json:"capped"`
	}
	_ = json.NewDecoder(e1.Body).Decode(&out1)
	e1.Body.Close()
	if out1.Queued != 2 || !out1.Capped {
		t.Fatalf("expected queued=2 capped=true, got %+v", out1)
	}

	e2, err := http.Post(ts.URL+"/api/enrich/missing", "application/json", nil)
	if err != nil {
		t.Fatalf("second enrich/missing: %v", err)
	}
	defer e2.Body.Close()
	if e2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after daily cap exhausted, got %d", e2.StatusCode)
	}
	if !strings.Contains(e2.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("expected JSON error response, got %q", e2.Header.Get("Content-Type"))
	}
}

func BenchmarkStaticAssetGzipServing(b *testing.B) {
	tmp := b.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "bench.db"))
	if err != nil {
		b.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv := NewServer(config.Config{AuthMode: "none", StorageBackend: "sqlite", DataDir: tmp}, store, nil, nil, nil)
	srv.staticAssets = map[string]staticAssetEntry{
		"styles.css": {
			raw:         bytes.Repeat([]byte("body{color:#111;margin:0;}\n"), 2000),
			gzipData:    gzipBytes(bytes.Repeat([]byte("body{color:#111;margin:0;}\n"), 2000)),
			etag:        `"benchcss123"`,
			contentType: "text/css; charset=utf-8",
		},
	}
	srv.assetHashes = map[string]string{"styles.css": "bench123"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/styles.css?v=bench123", nil)
		req.Header.Set("Accept-Encoding", "gzip, br")
		rec := httptest.NewRecorder()
		srv.handleStatic(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rec.Code)
		}
	}
}

func BenchmarkResizeImageFit(b *testing.B) {
	src := image.NewRGBA(image.Rect(0, 0, 1600, 2400))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := resizeImageFit(src, maxCoverWidth, maxCoverHeight)
		if out.Bounds().Dx() > maxCoverWidth {
			b.Fatalf("unexpected width %d", out.Bounds().Dx())
		}
	}
}

func BenchmarkListItemsSQLite(b *testing.B) {
	tmp := b.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "bench_items.db"))
	if err != nil {
		b.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	for i := 0; i < 200; i++ {
		_, err := store.CreateItem(ctx, db.ItemInput{
			Title:         "Spirou et Fantasio",
			SeriesName:    "Spirou",
			VolumeNumber:  "1",
			ItemType:      "comic",
			ReadingStatus: "read",
		})
		if err != nil {
			b.Fatalf("CreateItem: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, _, err := store.ListItems(ctx, db.ItemFilter{Query: "Spirou", Limit: 50})
		if err != nil || len(items) == 0 {
			b.Fatalf("ListItems failed: len=%d err=%v", len(items), err)
		}
	}
}

func BenchmarkSanitizeCSVCell(b *testing.B) {
	inputs := []string{"Normal Title", "=cmd|' /C calc'!A0", " \t+1234", "\ufeff=HYPERLINK(\"x\")"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sanitizeCSVCell(inputs[i%len(inputs)])
	}
}
