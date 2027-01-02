package blob

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobR117_LocalStoreNilAndSizeBoundaryContracts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	var nilStore *LocalStore
	if err := nilStore.Put(ctx, KindCovers, "dummy-r117.bin", []byte("abc"), "application/octet-stream"); err == nil {
		t.Fatal("nil LocalStore.Put succeeded, want error")
	}
	if _, _, err := nilStore.Get(ctx, KindCovers, "dummy-r117.bin"); err == nil {
		t.Fatal("nil LocalStore.Get succeeded, want error")
	}
	if _, err := nilStore.Stat(ctx, KindCovers, "dummy-r117.bin"); err == nil {
		t.Fatal("nil LocalStore.Stat succeeded, want error")
	}
	if rc, _, err := nilStore.OpenReader(ctx, KindCovers, "dummy-r117.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("nil LocalStore.OpenReader succeeded, want error")
	}
	if nilStore.Exists(ctx, KindCovers, "dummy-r117.bin") {
		t.Fatal("nil LocalStore.Exists = true, want false")
	}
	if err := nilStore.Delete(ctx, KindCovers, "dummy-r117.bin"); err == nil {
		t.Fatal("nil LocalStore.Delete succeeded, want error")
	}
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil LocalStore.Close = %v, want nil", err)
	}

	for _, badDir := range []string{"", "   ", t.TempDir() + "\x00bad", t.TempDir() + "\u00a0bad", t.TempDir() + "\u202ebad"} {
		badStore := NewLocalStore(badDir)
		if err := badStore.Put(ctx, KindCovers, "dummy-r117.bin", []byte("abc"), ""); err == nil {
			t.Errorf("Put with bad dataDir %q succeeded, want error", badDir)
		}
		if badStore.Exists(ctx, KindCovers, "dummy-r117.bin") {
			t.Errorf("Exists with bad dataDir %q = true, want false", badDir)
		}
	}

	dir := t.TempDir()
	ls := NewLocalStore(dir)
	defer ls.Close()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := ls.Put(cancelled, KindCovers, "c-r117.bin", []byte("abc"), ""); err == nil {
		t.Fatal("cancelled Put succeeded, want error")
	}
	if _, _, err := ls.Get(cancelled, KindCovers, "c-r117.bin"); err == nil {
		t.Fatal("cancelled Get succeeded, want error")
	}
	if _, err := ls.Stat(cancelled, KindCovers, "c-r117.bin"); err == nil {
		t.Fatal("cancelled Stat succeeded, want error")
	}
	if rc, _, err := ls.OpenReader(cancelled, KindCovers, "c-r117.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("cancelled OpenReader succeeded, want error")
	}
	if ls.Exists(cancelled, KindCovers, "c-r117.bin") {
		t.Fatal("cancelled Exists = true, want false")
	}
	if err := ls.Delete(cancelled, KindCovers, "c-r117.bin"); err == nil {
		t.Fatal("cancelled Delete succeeded, want error")
	}

	// Exists enforces a 60-byte minimum regular-file size.
	small59 := bytes.Repeat([]byte("a"), 59)
	exact60 := bytes.Repeat([]byte("b"), 60)
	if err := ls.Put(ctx, KindCovers, "r117-59.bin", small59, ""); err != nil {
		t.Fatalf("Put 59-byte blob: %v", err)
	}
	if ls.Exists(ctx, KindCovers, "r117-59.bin") {
		t.Fatal("Exists(59 bytes) = true, want false")
	}
	stat59, err := ls.Stat(ctx, KindCovers, "r117-59.bin")
	if err != nil {
		t.Fatalf("Stat 59-byte blob: %v", err)
	}
	sum59 := sha256.Sum256(small59)
	if stat59.Size != 59 || stat59.ETag != hex.EncodeToString(sum59[:]) {
		t.Fatalf("Stat(59 bytes) = %+v, want size 59 and matching sha256 etag", stat59)
	}
	if err := ls.Put(ctx, KindCovers, "r117-60.bin", exact60, ""); err != nil {
		t.Fatalf("Put 60-byte blob: %v", err)
	}
	if !ls.Exists(ctx, KindCovers, "r117-60.bin") {
		t.Fatal("Exists(60 bytes) = false, want true")
	}

	// Filename length boundary and ASCII-space trimming vs rejected whitespace/format chars.
	maxName := strings.Repeat("f", maxBlobFilenameLen-4) + ".bin"
	if err := ls.Put(ctx, KindSharedCovers, "  "+maxName+"  ", exact60, ""); err != nil {
		t.Fatalf("Put maxLen filename: %v", err)
	}
	gotData, _, err := ls.Get(ctx, KindSharedCovers, maxName)
	if err != nil || !bytes.Equal(gotData, exact60) {
		t.Fatalf("Get maxLen shared cover = (len=%d, %v), want exact60", len(gotData), err)
	}
	if err := ls.Delete(ctx, KindSharedCovers, maxName); err != nil {
		t.Fatalf("Delete maxLen shared cover: %v", err)
	}
	tooLongName := strings.Repeat("f", maxBlobFilenameLen+1)
	if err := ls.Put(ctx, KindCovers, tooLongName, exact60, ""); err == nil {
		t.Fatal("Put filename exceeding maxBlobFilenameLen succeeded, want error")
	}
	for _, badName := range []string{"\tr117.bin", "r117.bin\n", "r117\u00a0.bin", "r117\u202e.bin", " ", ".", ".."} {
		if err := ls.Put(ctx, KindCovers, badName, exact60, ""); err == nil {
			t.Errorf("Put(%q) succeeded, want error", badName)
		}
	}
}

func TestBlobR117_GCSStoreNilBucketAndMetadataSanitization(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	var nilStore *GCSStore
	emptyStore := &GCSStore{}
	for _, gs := range []*GCSStore{nilStore, emptyStore} {
		if err := gs.Put(ctx, KindCovers, "r117.bin", []byte("dummy"), "application/octet-stream"); err == nil {
			t.Fatal("uninitialized GCSStore.Put succeeded, want error")
		}
		if _, _, err := gs.Get(ctx, KindCovers, "r117.bin"); err == nil {
			t.Fatal("uninitialized GCSStore.Get succeeded, want error")
		}
		if _, err := gs.Stat(ctx, KindCovers, "r117.bin"); err == nil {
			t.Fatal("uninitialized GCSStore.Stat succeeded, want error")
		}
		if rc, _, err := gs.OpenReader(ctx, KindCovers, "r117.bin"); err == nil {
			_ = rc.Close()
			t.Fatal("uninitialized GCSStore.OpenReader succeeded, want error")
		}
		if gs.Exists(ctx, KindCovers, "r117.bin") {
			t.Fatal("uninitialized GCSStore.Exists = true, want false")
		}
		if err := gs.Delete(ctx, KindCovers, "r117.bin"); err == nil {
			t.Fatal("uninitialized GCSStore.Delete succeeded, want error")
		}
		if err := gs.Close(); err != nil {
			t.Fatalf("uninitialized GCSStore.Close = %v, want nil", err)
		}
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := NewGCSStore(cancelled, "valid-r117-bucket"); err == nil {
		t.Fatal("NewGCSStore with cancelled context succeeded, want error")
	}
	for _, badBucket := range []string{"", "   ", "bad\u00a0bucket", "bad\nbucket", "bad\u202ebucket"} {
		if _, err := NewGCSStore(ctx, badBucket); err == nil {
			t.Errorf("NewGCSStore(%q) succeeded, want error", badBucket)
		}
	}

	g, tr := newTestGCSStore(t)

	// Whitespace-only content type auto-detects cleanly; malformed/control headers fail before network.
	beforeReqs := tr.reqs.Load()
	for _, badCT := range []string{
		"image/jpeg\r\nX-Injected: 1",
		"image/png\u0085",
		"image/jpeg\u00a0",
		"text/" + strings.Repeat("a", 260),
		"image/jpeg/extra",
		"image/",
		"/jpeg",
		"image/jpeg, text/plain",
	} {
		if err := g.Put(ctx, KindCovers, "r117-badct.bin", []byte("dummy-r117"), badCT); err == nil {
			t.Errorf("Put with bad contentType %q succeeded, want error", badCT)
		}
	}
	if got := tr.reqs.Load(); got != beforeReqs {
		t.Fatalf("bad contentType made %d HTTP requests, want 0", got-beforeReqs)
	}

	payload := bytes.Repeat([]byte("dummy-r117-text-"), 4)
	if err := g.Put(ctx, KindCovers, "r117-wsct.txt", payload, "   "); err != nil {
		t.Fatalf("Put with whitespace contentType: %v", err)
	}
	wsMeta, err := g.Stat(ctx, KindCovers, "r117-wsct.txt")
	if err != nil {
		t.Fatalf("Stat r117-wsct.txt: %v", err)
	}
	if wsMeta.ContentType != http.DetectContentType(payload) {
		t.Fatalf("auto-detected ContentType = %q, want %q", wsMeta.ContentType, http.DetectContentType(payload))
	}

	// Stat ETag fallback hierarchy: MD5 > sanitized ETag > Generation > "".
	md5Raw := md5.Sum(payload)
	md5B64 := base64.StdEncoding.EncodeToString(md5Raw[:])
	md5Hex := hex.EncodeToString(md5Raw[:])

	tr.setObject("covers/etag-md5.bin", &fakeGCSObject{
		data:        payload,
		contentType: "image/jpeg\r\nBad: hdr",
		md5Hash:     md5B64,
		etag:        `"fallback-etag"`,
		generation:  42,
	})
	metaMD5, err := g.Stat(ctx, KindCovers, "etag-md5.bin")
	if err != nil {
		t.Fatalf("Stat etag-md5: %v", err)
	}
	if metaMD5.ETag != md5Hex || metaMD5.ContentType != "" {
		t.Fatalf("Stat etag-md5 = %+v, want ETag=%q and empty sanitized ContentType", metaMD5, md5Hex)
	}

	tr.setObject("covers/etag-quoted.bin", &fakeGCSObject{
		data:       payload,
		etag:       `"clean-r117-etag"`,
		generation: 43,
	})
	metaETag, err := g.Stat(ctx, KindCovers, "etag-quoted.bin")
	if err != nil {
		t.Fatalf("Stat etag-quoted: %v", err)
	}
	if metaETag.ETag != "clean-r117-etag" {
		t.Fatalf("Stat etag-quoted ETag = %q, want clean-r117-etag", metaETag.ETag)
	}

	tr.setObject("covers/etag-gen.bin", &fakeGCSObject{
		data:       payload,
		etag:       `"bad,etag;with spaces"`,
		generation: 777,
	})
	metaGen, err := g.Stat(ctx, KindCovers, "etag-gen.bin")
	if err != nil {
		t.Fatalf("Stat etag-gen: %v", err)
	}
	if metaGen.ETag != "777" {
		t.Fatalf("Stat etag-gen ETag = %q, want 777", metaGen.ETag)
	}

	// OpenReader sniffing across 0-byte, 512-byte exact, and 513-byte payloads with empty/invalid ContentType.
	for _, size := range []int{0, 512, 513} {
		data := bytes.Repeat([]byte("Z"), size)
		name := fmt.Sprintf("sniff-%d.bin", size)
		tr.setObject("covers/"+name, &fakeGCSObject{
			data:        data,
			contentType: "invalid\u0085/type",
		})
		rc, meta, err := g.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", name, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, data) {
			t.Fatalf("OpenReader(%s) bytes mismatch: len=%d want=%d err=%v", name, len(got), len(data), rErr)
		}
		wantCT := http.DetectContentType(data[:min(len(data), 512)])
		if meta.ContentType != wantCT || meta.Size != int64(size) {
			t.Fatalf("OpenReader(%s) meta = %+v, want ct=%q size=%d", name, meta, wantCT, size)
		}
	}

	// Exists 60-byte threshold and negative size rejection (-2).
	tr.setObject("covers/r117-small.bin", &fakeGCSObject{data: bytes.Repeat([]byte("s"), 59)})
	if g.Exists(ctx, KindCovers, "r117-small.bin") {
		t.Fatal("GCS Exists(59 bytes) = true, want false")
	}
	tr.setObject("covers/r117-min.bin", &fakeGCSObject{data: bytes.Repeat([]byte("m"), 60)})
	if !g.Exists(ctx, KindCovers, "r117-min.bin") {
		t.Fatal("GCS Exists(60 bytes) = false, want true")
	}
	tr.customReadBody = func(key string) (io.ReadCloser, int64, string) {
		if key == "covers/r117-neg2.bin" {
			return io.NopCloser(bytes.NewReader([]byte("dummy"))), -2, "application/octet-stream"
		}
		return nil, 0, ""
	}
	tr.setObject("covers/r117-neg2.bin", &fakeGCSObject{data: []byte("dummy"), size: -2, sizeSet: true})
	if _, _, err := g.Get(ctx, KindCovers, "r117-neg2.bin"); err == nil {
		t.Fatal("GCS Get with size -2 succeeded, want error")
	}
	if rc, _, err := g.OpenReader(ctx, KindCovers, "r117-neg2.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("GCS OpenReader with size -2 succeeded, want error")
	}
}

func TestBlobR117_GCSAndLocalConcurrentMixedKindRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	defer ls.Close()
	g, _ := newTestGCSStore(t)

	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r117-%d", id))
			payload := bytes.Repeat([]byte(fmt.Sprintf("r117-mixed-%d-", id)), 8)

			for i := 0; i < 20; i++ {
				kind := kinds[(id+i)%len(kinds)]
				name := fmt.Sprintf("blob-r117-%d-%d.bin", id, i%4)

				// LocalStore round-trip.
				if err := ls.Put(tCtx, kind, name, payload, ""); err != nil {
					errCh <- fmt.Errorf("local Put(%s/%s): %w", kind, name, err)
					return
				}
				if meta, err := ls.Stat(tCtx, kind, name); err != nil || meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("local Stat(%s/%s): meta=%+v err=%v", kind, name, meta, err)
					return
				}
				if i%2 == 0 {
					if err := ls.Delete(tCtx, kind, name); err != nil {
						errCh <- fmt.Errorf("local Delete(%s/%s): %w", kind, name, err)
						return
					}
				}

				// Offline GCSStore round-trip with streaming read + zero-length read probe.
				if err := g.Put(tCtx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put(%s/%s): %w", kind, name, err)
					return
				}
				if !g.Exists(tCtx, kind, name) {
					errCh <- fmt.Errorf("gcs Exists(%s/%s) = false", kind, name)
					return
				}
				rc, meta, err := g.OpenReader(tCtx, kind, name)
				if err != nil {
					errCh <- fmt.Errorf("gcs OpenReader(%s/%s): %w", kind, name, err)
					return
				}
				if n0, err0 := rc.Read(nil); n0 != 0 || err0 != nil {
					_ = rc.Close()
					errCh <- fmt.Errorf("gcs Read(nil) = (%d, %v)", n0, err0)
					return
				}
				got, rErr := io.ReadAll(rc)
				// Confirm EOF idempotency on boundedReadCloser.
				var probe [4]byte
				nEOF, errEOF := rc.Read(probe[:])
				_ = rc.Close()
				if rErr != nil || !bytes.Equal(got, payload) || meta.Size != int64(len(payload)) || nEOF != 0 || errEOF != io.EOF {
					errCh <- fmt.Errorf("gcs stream mismatch(%s/%s): rErr=%v len=%d eof=(%d,%v)", kind, name, rErr, len(got), nEOF, errEOF)
					return
				}
				if i%3 == 0 {
					if err := g.Delete(tCtx, kind, name); err != nil {
						errCh <- fmt.Errorf("gcs Delete(%s/%s): %w", kind, name, err)
						return
					}
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
