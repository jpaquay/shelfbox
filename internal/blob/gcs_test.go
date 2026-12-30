package blob

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/api/option"
)

var (
	_ Store       = (*GCSStore)(nil)
	_ StreamStore = (*GCSStore)(nil)
)

const testGCSBucket = "shelfbox-test-bucket"

type fakeGCSObject struct {
	data        []byte
	contentType string
	md5Hash     string // base64-encoded MD5
	etag        string
	generation  int64
	size        int64 // overrides int64(len(data)) when sizeSet is true
	sizeSet     bool
}

func (o *fakeGCSObject) effectiveSize() int64 {
	if o.sizeSet {
		return o.size
	}
	return int64(len(o.data))
}

type fakeGCSTransport struct {
	mu      sync.Mutex
	bucket  string
	objects map[string]*fakeGCSObject
	nextGen int64
	reqs    atomic.Int64
	lastKey string

	// Fault-injection hooks; nil means normal in-memory behavior.
	beforeRoundTrip func(req *http.Request) (*http.Response, error)
	customReadBody  func(key string) (io.ReadCloser, int64, string)
}

func newFakeGCSTransport(bucket string) *fakeGCSTransport {
	return &fakeGCSTransport{
		bucket:  bucket,
		objects: make(map[string]*fakeGCSObject),
		nextGen: 100,
	}
}

func (f *fakeGCSTransport) setObject(key string, obj *fakeGCSObject) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if obj.generation == 0 {
		f.nextGen++
		obj.generation = f.nextGen
	}
	f.objects[key] = obj
}

func (f *fakeGCSTransport) getObject(key string) (*fakeGCSObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return nil, false
	}
	cp := *obj
	if obj.data != nil {
		cp.data = append([]byte(nil), obj.data...)
	}
	return &cp, true
}

func (f *fakeGCSTransport) getLastKey() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastKey
}

func (f *fakeGCSTransport) setLastKey(k string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastKey = k
}

func (f *fakeGCSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.reqs.Add(1)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if f.beforeRoundTrip != nil {
		if resp, err := f.beforeRoundTrip(req); resp != nil || err != nil {
			return resp, err
		}
	}

	path := req.URL.EscapedPath()
	uploadPrefix := "/upload/storage/v1/b/" + f.bucket + "/o"
	objPrefix := "/storage/v1/b/" + f.bucket + "/o/"
	downloadObjPrefix := "/download/storage/v1/b/" + f.bucket + "/o/"
	xmlPrefix := "/" + f.bucket + "/"

	switch {
	case req.Method == http.MethodPost && strings.HasPrefix(path, uploadPrefix):
		return f.handleUpload(req)
	case req.Method == http.MethodGet && strings.HasPrefix(path, objPrefix):
		key, err := url.PathUnescape(strings.TrimPrefix(path, objPrefix))
		if err != nil {
			return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"bad key"}}`), nil
		}
		if req.URL.Query().Get("alt") == "media" {
			return f.handleDownload(key)
		}
		return f.handleAttrs(key)
	case req.Method == http.MethodGet && strings.HasPrefix(path, downloadObjPrefix):
		key, err := url.PathUnescape(strings.TrimPrefix(path, downloadObjPrefix))
		if err != nil {
			return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"bad key"}}`), nil
		}
		return f.handleDownload(key)
	case req.Method == http.MethodGet && strings.HasPrefix(path, xmlPrefix):
		key, err := url.PathUnescape(strings.TrimPrefix(path, xmlPrefix))
		if err != nil {
			return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"bad key"}}`), nil
		}
		return f.handleDownload(key)
	case req.Method == http.MethodDelete && strings.HasPrefix(path, objPrefix):
		key, err := url.PathUnescape(strings.TrimPrefix(path, objPrefix))
		if err != nil {
			return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"bad key"}}`), nil
		}
		return f.handleDelete(key)
	default:
		return jsonResp(http.StatusNotFound, fmt.Sprintf(`{"error":{"code":404,"message":"unhandled route %s %s"}}`, req.Method, path)), nil
	}
}

func (f *fakeGCSTransport) handleUpload(req *http.Request) (*http.Response, error) {
	ct := req.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"invalid content-type"}}`), nil
	}

	var meta struct {
		Name        string `json:"name"`
		ContentType string `json:"contentType"`
	}
	var payload []byte

	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(req.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(part)
			if err != nil {
				return nil, err
			}
			if strings.Contains(part.Header.Get("Content-Type"), "application/json") && meta.Name == "" {
				if err := json.Unmarshal(b, &meta); err != nil {
					return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"invalid metadata json"}}`), nil
				}
			} else {
				payload = b
				if meta.ContentType == "" {
					meta.ContentType = part.Header.Get("Content-Type")
				}
			}
		}
	} else {
		meta.Name = req.URL.Query().Get("name")
		meta.ContentType = ct
		payload, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}

	if meta.Name == "" {
		return jsonResp(http.StatusBadRequest, `{"error":{"code":400,"message":"missing object name"}}`), nil
	}
	sum := md5.Sum(payload)
	f.setLastKey(meta.Name)
	obj := &fakeGCSObject{
		data:        payload,
		contentType: meta.ContentType,
		md5Hash:     base64.StdEncoding.EncodeToString(sum[:]),
		etag:        fmt.Sprintf(`"etag-%d"`, len(payload)),
	}
	f.setObject(meta.Name, obj)
	return f.attrsJSONResp(meta.Name, obj), nil
}

func (f *fakeGCSTransport) handleAttrs(key string) (*http.Response, error) {
	f.setLastKey(key)
	obj, ok := f.getObject(key)
	if !ok {
		return jsonResp(http.StatusNotFound, `{"error":{"code":404,"message":"No such object"}}`), nil
	}
	return f.attrsJSONResp(key, obj), nil
}

func (f *fakeGCSTransport) handleDownload(key string) (*http.Response, error) {
	f.setLastKey(key)
	if f.customReadBody != nil {
		body, size, ct := f.customReadBody(key)
		h := make(http.Header)
		if ct != "" {
			h.Set("Content-Type", ct)
		}
		if size >= 0 {
			h.Set("Content-Length", strconv.FormatInt(size, 10))
			h.Set("X-Goog-Stored-Content-Length", strconv.FormatInt(size, 10))
		}
		h.Set("X-Goog-Generation", "777")
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        h,
			ContentLength: size,
			Body:          body,
		}, nil
	}
	obj, ok := f.getObject(key)
	if !ok {
		return jsonResp(http.StatusNotFound, `{"error":{"code":404,"message":"No such object"}}`), nil
	}
	h := make(http.Header)
	if obj.contentType != "" {
		h.Set("Content-Type", obj.contentType)
	}
	h.Set("Content-Length", strconv.Itoa(len(obj.data)))
	h.Set("X-Goog-Stored-Content-Length", strconv.Itoa(len(obj.data)))
	h.Set("X-Goog-Generation", strconv.FormatInt(obj.generation, 10))
	if obj.etag != "" {
		h.Set("Etag", obj.etag)
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        h,
		ContentLength: int64(len(obj.data)),
		Body:          io.NopCloser(bytes.NewReader(obj.data)),
	}, nil
}

func (f *fakeGCSTransport) handleDelete(key string) (*http.Response, error) {
	f.setLastKey(key)
	f.mu.Lock()
	_, ok := f.objects[key]
	if ok {
		delete(f.objects, key)
	}
	f.mu.Unlock()
	if !ok {
		return jsonResp(http.StatusNotFound, `{"error":{"code":404,"message":"No such object"}}`), nil
	}
	return &http.Response{
		StatusCode: http.StatusNoContent,
		Header:     make(http.Header),
		Body:       http.NoBody,
	}, nil
}

func (f *fakeGCSTransport) attrsJSONResp(key string, obj *fakeGCSObject) *http.Response {
	body := map[string]any{
		"kind":       "storage#object",
		"bucket":     f.bucket,
		"name":       key,
		"size":       strconv.FormatInt(obj.effectiveSize(), 10),
		"generation": strconv.FormatInt(obj.generation, 10),
	}
	if obj.contentType != "" {
		body["contentType"] = obj.contentType
	}
	if obj.md5Hash != "" {
		body["md5Hash"] = obj.md5Hash
	}
	if obj.etag != "" {
		body["etag"] = obj.etag
	}
	raw, _ := json.Marshal(body)
	return jsonResp(http.StatusOK, string(raw))
}

func jsonResp(status int, body string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestGCSStore(t *testing.T) (*GCSStore, *fakeGCSTransport) {
	t.Helper()
	tr := newFakeGCSTransport(testGCSBucket)
	hc := &http.Client{Transport: tr}
	client, err := storage.NewClient(
		context.Background(),
		option.WithHTTPClient(hc),
		option.WithEndpoint("https://storage.example.test/storage/v1/"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("storage.NewClient: %v", err)
	}
	client.SetRetry(storage.WithMaxAttempts(1), storage.WithPolicy(storage.RetryNever))
	g := &GCSStore{
		client: client,
		bucket: testGCSBucket,
	}
	t.Cleanup(func() { _ = g.Close() })
	return g, tr
}

func TestNewGCSStoreValidationAndEmulator(t *testing.T) {
	ctx := context.Background()

	for _, name := range []string{"", "   ", "\t\n"} {
		g, err := NewGCSStore(ctx, name)
		if err == nil || !strings.Contains(err.Error(), "GCS_BUCKET is required") {
			t.Fatalf("NewGCSStore(%q): expected GCS_BUCKET is required error, got store=%v err=%v", name, g, err)
		}
	}

	// STORAGE_EMULATOR_HOST allows constructing a client offline without ADC.
	t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")
	g, err := NewGCSStore(ctx, "  my-trimmed-bucket  ")
	if err != nil {
		t.Fatalf("NewGCSStore with emulator host: %v", err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if g.bucket != "my-trimmed-bucket" {
		t.Fatalf("expected trimmed bucket name %q, got %q", "my-trimmed-bucket", g.bucket)
	}
}

func TestNewGCSStoreClientError(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent/shelfbox-creds.json")
	g, err := NewGCSStore(context.Background(), "valid-bucket")
	if err == nil {
		_ = g.Close()
		t.Fatal("expected error when credentials file does not exist")
	}
	if !strings.Contains(err.Error(), "create gcs client:") {
		t.Fatalf("expected wrapped client creation error, got %v", err)
	}
}

func TestIsValidTenantUID(t *testing.T) {
	valid := []string{
		"u",
		"uid-123",
		"user_01.test",
		strings.Repeat("a", 128),
	}
	for _, uid := range valid {
		if !isValidTenantUID(uid) {
			t.Errorf("isValidTenantUID(%q) = false, want true", uid)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"a..b",
		"..leading",
		"trailing..",
		"a/b",
		`a\b`,
		"has space",
		"has\ttab",
		"has\rcr",
		"has\nlf",
		"has?query",
		"has#frag",
		"has@at",
		"has%pct",
		"ctrl\x00nul",
		"ctrl\x1fsep",
		"ctrl\x7fdel",
		strings.Repeat("a", 129),
	}
	for _, uid := range invalid {
		if isValidTenantUID(uid) {
			t.Errorf("isValidTenantUID(%q) = true, want false", uid)
		}
	}
}

func TestGCSObjectKeyEdgeCases(t *testing.T) {
	g := &GCSStore{bucket: testGCSBucket}
	ctx := context.Background()

	cases := []struct {
		name     string
		ctx      context.Context
		kind     string
		filename string
		wantKey  string
		wantErr  bool
	}{
		{
			name:     "empty uid defaults to covers prefix",
			ctx:      ctx,
			kind:     KindCovers,
			filename: "  book.jpg  ",
			wantKey:  "covers/book.jpg",
		},
		{
			name:     "empty uid defaults to scans prefix",
			ctx:      ctx,
			kind:     KindScans,
			filename: "scan.png",
			wantKey:  "scans/scan.png",
		},
		{
			name:     "traversal filename rejected for scans",
			ctx:      ctx,
			kind:     KindScans,
			filename: "../../etc/scan.png",
			wantErr:  true,
		},
		{
			name:     "default uid uses covers prefix",
			ctx:      db.WithUserID(ctx, db.DefaultUserID),
			kind:     KindCovers,
			filename: "cover.webp",
			wantKey:  "covers/cover.webp",
		},
		{
			name:     "tenant uid scopes covers under users prefix",
			ctx:      db.WithUserID(ctx, "tenant-42"),
			kind:     KindCovers,
			filename: "cover.jpg",
			wantKey:  "users/tenant-42/covers/cover.jpg",
		},
		{
			name:     "nested traversal filename rejected for covers",
			ctx:      db.WithUserID(ctx, "tenant-42"),
			kind:     KindCovers,
			filename: "../nested/cover.jpg",
			wantErr:  true,
		},
		{
			name:     "tenant uid scopes scans under scans prefix",
			ctx:      db.WithUserID(ctx, "tenant-42"),
			kind:     KindScans,
			filename: "s1.jpg",
			wantKey:  "scans/tenant-42/s1.jpg",
		},
		{
			name:     "shared covers ignore tenant uid even if invalid",
			ctx:      db.WithUserID(ctx, "../evil"),
			kind:     KindSharedCovers,
			filename: "sha.jpg",
			wantKey:  "shared/covers/sha.jpg",
		},
		{
			name:     "invalid kind rejected",
			ctx:      ctx,
			kind:     "backups",
			filename: "x.jpg",
			wantErr:  true,
		},
		{
			name:     "invalid tenant uid rejected for covers",
			ctx:      db.WithUserID(ctx, "bad/uid"),
			kind:     KindCovers,
			filename: "x.jpg",
			wantErr:  true,
		},
		{
			name:     "dotdot filename rejected",
			ctx:      ctx,
			kind:     KindCovers,
			filename: "..",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := g.objectKey(tc.ctx, tc.kind, tc.filename)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got key %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantKey {
				t.Fatalf("got key %q, want %q", got, tc.wantKey)
			}
		})
	}
}

func TestGCSStorePutGetDeleteAndContentTypeDetection(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := db.WithUserID(context.Background(), "uid-abc")
	pngData := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0}, 80)...)

	// Traversal filename with slashes is rejected outright.
	if err := g.Put(ctx, KindCovers, "../evil/book.png", pngData, "image/png"); err == nil {
		t.Fatal("expected Put to reject filename with slashes")
	}
	// Explicit content type and tenant scoping on Put.
	if err := g.Put(ctx, KindCovers, "book.png", pngData, "image/png"); err != nil {
		t.Fatalf("Put explicit CT: %v", err)
	}
	wantKey := "users/uid-abc/covers/book.png"
	if gotKey := tr.getLastKey(); gotKey != wantKey {
		t.Fatalf("Put used key %q, want %q", gotKey, wantKey)
	}
	obj, ok := tr.getObject(wantKey)
	if !ok {
		t.Fatalf("object %q not found in fake GCS", wantKey)
	}
	if obj.contentType != "image/png" || !bytes.Equal(obj.data, pngData) {
		t.Fatalf("stored object mismatch: ct=%q len=%d", obj.contentType, len(obj.data))
	}

	// Blank/whitespace contentType triggers MIME sniffing on Put.
	if err := g.Put(ctx, KindScans, "scan.png", pngData, "   "); err != nil {
		t.Fatalf("Put blank CT: %v", err)
	}
	scanKey := "scans/uid-abc/scan.png"
	scanObj, ok := tr.getObject(scanKey)
	if !ok {
		t.Fatalf("object %q not found in fake GCS", scanKey)
	}
	if scanObj.contentType != "image/png" {
		t.Fatalf("expected sniffed image/png on Put, got %q", scanObj.contentType)
	}

	// Get returns exact bytes and stored Content-Type.
	got, ct, err := g.Get(ctx, KindCovers, "book.png")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, pngData) || ct != "image/png" {
		t.Fatalf("Get mismatch: ct=%q len=%d", ct, len(got))
	}

	// Get with empty stored Content-Type falls back to http.DetectContentType.
	tr.setObject("shared/covers/no-ct.png", &fakeGCSObject{data: pngData, contentType: ""})
	got, ct, err = g.Get(ctx, KindSharedCovers, "no-ct.png")
	if err != nil {
		t.Fatalf("Get no-ct: %v", err)
	}
	if !bytes.Equal(got, pngData) || ct != "image/png" {
		t.Fatalf("Get no-ct mismatch: ct=%q len=%d", ct, len(got))
	}

	// Delete removes existing object and is idempotent on missing objects.
	if err := g.Delete(ctx, KindCovers, "book.png"); err != nil {
		t.Fatalf("Delete existing: %v", err)
	}
	if _, _, err := g.Get(ctx, KindCovers, "book.png"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get after Delete: expected os.ErrNotExist, got %v", err)
	}
	if err := g.Delete(ctx, KindCovers, "book.png"); err != nil {
		t.Fatalf("Delete missing should succeed idempotently, got %v", err)
	}
}

func TestGCSStoreStatETagPrecedenceAndErrors(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	rawMD5 := md5.Sum([]byte("shelfbox"))
	md5B64 := base64.StdEncoding.EncodeToString(rawMD5[:])
	md5Hex := hex.EncodeToString(rawMD5[:])

	tr.setObject("covers/with-md5.jpg", &fakeGCSObject{
		data:        bytes.Repeat([]byte("M"), 100),
		contentType: "image/jpeg",
		md5Hash:     md5B64,
		etag:        `"should-not-win"`,
		generation:  42,
	})
	meta, err := g.Stat(ctx, KindCovers, "with-md5.jpg")
	if err != nil {
		t.Fatalf("Stat with-md5: %v", err)
	}
	if meta.ETag != md5Hex || meta.ContentType != "image/jpeg" || meta.Size != 100 {
		t.Fatalf("Stat with-md5 mismatch: %+v (want etag=%s)", meta, md5Hex)
	}

	tr.setObject("covers/with-etag.jpg", &fakeGCSObject{
		data:        bytes.Repeat([]byte("E"), 75),
		contentType: "image/jpeg",
		etag:        `"quoted-etag"`,
		generation:  99,
	})
	meta, err = g.Stat(ctx, KindCovers, "with-etag.jpg")
	if err != nil {
		t.Fatalf("Stat with-etag: %v", err)
	}
	if meta.ETag != "quoted-etag" || meta.Size != 75 {
		t.Fatalf("Stat with-etag mismatch: %+v", meta)
	}

	tr.setObject("covers/with-gen.jpg", &fakeGCSObject{
		data:        bytes.Repeat([]byte("G"), 64),
		contentType: "image/jpeg",
		generation:  1234567,
	})
	meta, err = g.Stat(ctx, KindCovers, "with-gen.jpg")
	if err != nil {
		t.Fatalf("Stat with-gen: %v", err)
	}
	if meta.ETag != "1234567" || meta.Size != 64 {
		t.Fatalf("Stat with-gen mismatch: %+v", meta)
	}

	// Missing object returns os.ErrNotExist.
	if _, err := g.Stat(ctx, KindCovers, "missing.jpg"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat missing: expected os.ErrNotExist, got %v", err)
	}
}

func TestGCSStoreOpenReaderStreamingAndSniffing(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	// Explicit Content-Type streams directly.
	large := bytes.Repeat([]byte("Z"), 1024)
	tr.setObject("covers/typed.bin", &fakeGCSObject{
		data:        large,
		contentType: "application/octet-stream",
	})
	rc, meta, err := g.OpenReader(ctx, KindCovers, "typed.bin")
	if err != nil {
		t.Fatalf("OpenReader typed: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll typed: %v", err)
	}
	if !bytes.Equal(got, large) || meta.ContentType != "application/octet-stream" || meta.Size != int64(len(large)) {
		t.Fatalf("OpenReader typed mismatch: meta=%+v len=%d", meta, len(got))
	}

	// Empty Content-Type sniffs first 512 bytes and preserves full payload (> 512 bytes).
	pngLong := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("P"), 1024)...)
	tr.setObject("covers/sniff-long.png", &fakeGCSObject{data: pngLong, contentType: ""})
	rc, meta, err = g.OpenReader(ctx, KindCovers, "sniff-long.png")
	if err != nil {
		t.Fatalf("OpenReader sniff-long: %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll sniff-long: %v", err)
	}
	if !bytes.Equal(got, pngLong) || meta.ContentType != "image/png" || meta.Size != int64(len(pngLong)) {
		t.Fatalf("OpenReader sniff-long mismatch: meta=%+v len=%d (want %d)", meta, len(got), len(pngLong))
	}

	// Empty Content-Type with payload < 512 bytes (io.ErrUnexpectedEOF path).
	shortText := []byte("hello shelfbox")
	tr.setObject("covers/sniff-short.txt", &fakeGCSObject{data: shortText, contentType: ""})
	rc, meta, err = g.OpenReader(ctx, KindCovers, "sniff-short.txt")
	if err != nil {
		t.Fatalf("OpenReader sniff-short: %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll sniff-short: %v", err)
	}
	if !bytes.Equal(got, shortText) || !strings.HasPrefix(meta.ContentType, "text/plain") || meta.Size != int64(len(shortText)) {
		t.Fatalf("OpenReader sniff-short mismatch: meta=%+v got=%q", meta, string(got))
	}

	// Empty Content-Type with 0-byte object (io.EOF path).
	tr.setObject("covers/sniff-empty.bin", &fakeGCSObject{data: nil, contentType: ""})
	rc, meta, err = g.OpenReader(ctx, KindCovers, "sniff-empty.bin")
	if err != nil {
		t.Fatalf("OpenReader sniff-empty: %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll sniff-empty: %v", err)
	}
	if len(got) != 0 || meta.Size != 0 || meta.ContentType == "" {
		t.Fatalf("OpenReader sniff-empty mismatch: meta=%+v len=%d", meta, len(got))
	}

	// Missing object returns os.ErrNotExist.
	if _, _, err := g.OpenReader(ctx, KindCovers, "missing.png"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReader missing: expected os.ErrNotExist, got %v", err)
	}
}

func TestGCSStoreExistsBoundaries(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	tr.setObject("covers/size-60.jpg", &fakeGCSObject{data: bytes.Repeat([]byte("A"), 60)})
	tr.setObject("covers/size-59.jpg", &fakeGCSObject{data: bytes.Repeat([]byte("A"), 59)})
	tr.setObject("covers/size-0.jpg", &fakeGCSObject{data: nil})

	if !g.Exists(ctx, KindCovers, "size-60.jpg") {
		t.Fatal("expected Exists=true for size 60")
	}
	if g.Exists(ctx, KindCovers, "size-59.jpg") {
		t.Fatal("expected Exists=false for size 59")
	}
	if g.Exists(ctx, KindCovers, "size-0.jpg") {
		t.Fatal("expected Exists=false for size 0")
	}
	if g.Exists(ctx, KindCovers, "missing.jpg") {
		t.Fatal("expected Exists=false for missing object")
	}
	if g.Exists(ctx, "invalid", "size-60.jpg") {
		t.Fatal("expected Exists=false for invalid kind")
	}
	if tr.reqs.Load() == 0 {
		t.Fatal("expected fake GCS transport to receive requests")
	}
}

type zeroLimitReader struct {
	remaining int64
}

func (z *zeroLimitReader) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > z.remaining {
		n = z.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = 'x'
	}
	z.remaining -= n
	return int(n), nil
}

func (z *zeroLimitReader) Close() error { return nil }

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

func TestGCSStoreSizeLimitAndReadErrors(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	// Get rejects objects larger than maxBlobReadBytes without buffering unbounded data.
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return &zeroLimitReader{remaining: maxBlobReadBytes + 1}, maxBlobReadBytes + 1, "application/octet-stream"
	}
	_, _, err := g.Get(ctx, KindCovers, "too-big.bin")
	if err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}

	// Read error during Get: storage.Reader attempts to reopen; returning HTTP 500 on reopen fails cleanly.
	var brokenCalls atomic.Int32
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "broken.bin") && brokenCalls.Add(1) > 1 {
			return jsonResp(http.StatusInternalServerError, `{"error":{"code":500,"message":"reopen failed"}}`), nil
		}
		return nil, nil
	}
	boom := errors.New("stream reset")
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return errReadCloser{err: boom}, -1, "application/octet-stream"
	}
	if _, _, err := g.Get(ctx, KindCovers, "broken.bin"); err == nil {
		t.Fatal("expected Get read error on broken stream")
	}

	// Read error during OpenReader MIME sniff closes reader and propagates reopen error.
	var sniffCalls atomic.Int32
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "broken-sniff.bin") && sniffCalls.Add(1) > 1 {
			return jsonResp(http.StatusInternalServerError, `{"error":{"code":500,"message":"sniff reopen failed"}}`), nil
		}
		return nil, nil
	}
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return errReadCloser{err: boom}, -1, ""
	}
	if _, _, err := g.OpenReader(ctx, KindCovers, "broken-sniff.bin"); err == nil {
		t.Fatal("expected OpenReader sniff error on broken stream")
	}
}

func TestGCSStoreHTTPErrorPropagationAndInvalidInputShortCircuit(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	// Invalid kind/filename/UID must fail before issuing any HTTP requests.
	before := tr.reqs.Load()
	if err := g.Put(ctx, "invalid", "a.jpg", []byte("x"), "image/jpeg"); err == nil {
		t.Fatal("expected Put invalid kind error")
	}
	if _, _, err := g.Get(ctx, KindCovers, ".."); err == nil {
		t.Fatal("expected Get invalid filename error")
	}
	if _, err := g.Stat(db.WithUserID(ctx, "bad/uid"), KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Stat invalid uid error")
	}
	if _, _, err := g.OpenReader(ctx, "invalid", "a.jpg"); err == nil {
		t.Fatal("expected OpenReader invalid kind error")
	}
	if g.Exists(ctx, KindCovers, "bad\x00name") {
		t.Fatal("expected Exists=false for control char")
	}
	if err := g.Delete(ctx, "invalid", "a.jpg"); err == nil {
		t.Fatal("expected Delete invalid kind error")
	}
	if after := tr.reqs.Load(); after != before {
		t.Fatalf("expected 0 HTTP requests on invalid inputs, got %d", after-before)
	}

	// Non-404 HTTP errors propagate on every operation (and are not mapped to os.ErrNotExist).
	tr.beforeRoundTrip = func(*http.Request) (*http.Response, error) {
		return jsonResp(http.StatusForbidden, `{"error":{"code":403,"message":"access denied"}}`), nil
	}
	if err := g.Put(ctx, KindCovers, "a.jpg", []byte("data"), "image/jpeg"); err == nil {
		t.Fatal("expected Put 403 error")
	}
	if _, _, err := g.Get(ctx, KindCovers, "a.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected Get non-ErrNotExist 403 error, got %v", err)
	}
	if _, err := g.Stat(ctx, KindCovers, "a.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected Stat non-ErrNotExist 403 error, got %v", err)
	}
	if _, _, err := g.OpenReader(ctx, KindCovers, "a.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected OpenReader non-ErrNotExist 403 error, got %v", err)
	}
	if g.Exists(ctx, KindCovers, "a.jpg") {
		t.Fatal("expected Exists=false on 403")
	}
	if err := g.Delete(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Delete 403 error")
	}
}

func TestGCSStoreContextCancellation(t *testing.T) {
	g, tr := newTestGCSStore(t)

	// Pre-canceled context fails promptly on all operations.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if err := g.Put(canceled, KindCovers, "c.jpg", []byte("data"), "image/jpeg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled: expected context.Canceled, got %v", err)
	}
	if _, _, err := g.Get(canceled, KindCovers, "c.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled: expected context.Canceled, got %v", err)
	}
	if _, err := g.Stat(canceled, KindCovers, "c.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled: expected context.Canceled, got %v", err)
	}
	if _, _, err := g.OpenReader(canceled, KindCovers, "c.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenReader canceled: expected context.Canceled, got %v", err)
	}
	if g.Exists(canceled, KindCovers, "c.jpg") {
		t.Fatal("Exists canceled: expected false")
	}
	if err := g.Delete(canceled, KindCovers, "c.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled: expected context.Canceled, got %v", err)
	}

	// Deadline exceeded mid-request propagates cleanly.
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if err := g.Put(shortCtx, KindCovers, "slow.jpg", []byte("data"), "image/jpeg"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put timeout: expected context.DeadlineExceeded, got %v", err)
	}
}
