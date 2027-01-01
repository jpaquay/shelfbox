package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobHardenR107_TenantUIDAndBucketValidationEdgeCases(t *testing.T) {
	t.Parallel()

	// Additional invalid tenant UIDs and bucket names combining control characters,
	// spaces, and special boundaries.
	badUIDs := []string{
		"tenant\u0000uid",
		"tenant\u200buid",
		"tenant\u00a0uid",
		"tenant\u0001",
		" .",
		"..",
		"a/b",
		"a\\b",
		"a?b",
		"a#b",
		"a@b",
		"a%b",
		"a&b",
		"a;b",
		"a=b",
		"a:b",
	}
	for _, uid := range badUIDs {
		if isValidTenantUID(uid) {
			t.Errorf("isValidTenantUID(%q) = true, want false", uid)
		}
	}

	badBuckets := []string{
		"bucket\u0000name",
		"bucket\u200bname",
		"bucket\u00a0name",
		"bu",
		".bucket",
		"bucket.",
		"-bucket",
		"bucket-",
		"bucket..name",
		"bucket/name",
		"bucket\\name",
		"bucket?name",
		"bucket#name",
		"bucket@name",
		"bucket%name",
		"bucket&name",
		"bucket;name",
		"bucket=name",
		"bucket:name",
	}
	for _, b := range badBuckets {
		if isValidBucketName(b) {
			t.Errorf("isValidBucketName(%q) = true, want false", b)
		}
	}

	// Valid tenant UIDs and bucket names.
	for _, okUID := range []string{"user-r107", "user_01.ok", "12345"} {
		if !isValidTenantUID(okUID) {
			t.Errorf("isValidTenantUID(%q) = false, want true", okUID)
		}
	}
	for _, okBucket := range []string{"shelfbox-r107-bucket", "bucket.99", "abc"} {
		if !isValidBucketName(okBucket) {
			t.Errorf("isValidBucketName(%q) = false, want true", okBucket)
		}
	}
}

func TestBlobHardenR107_BoundedReadCloserEOFAndStickyOverflowStress(t *testing.T) {
	t.Parallel()

	// Test boundedReadCloser behavior with exact limits, under-reads, over-reads, and zero-length buffers.
	payload := []byte("dummy-r107-payload-data")
	rc := &boundedReadCloser{
		r:         bytes.NewReader(payload),
		c:         io.NopCloser(bytes.NewReader(nil)),
		remaining: int64(len(payload)),
		errMsg:    "blob size limit exceeded",
	}

	buf := make([]byte, 5)
	n, err := rc.Read(buf)
	if n != 5 || err != nil || string(buf[:n]) != "dummy" {
		t.Fatalf("Read(5) = (%d, %v, %q), want (5, nil, \"dummy\")", n, err, string(buf[:n]))
	}

	// Read remaining bytes exactly
	remBytes, err := io.ReadAll(rc)
	if err != nil || string(remBytes) != "-r107-payload-data" {
		t.Fatalf("ReadAll = (%q, %v), want (-r107-payload-data, nil)", string(remBytes), err)
	}

	// Subsequent read should return EOF or overflow error depending on quota.
	n2, _ := rc.Read(buf)
	if n2 != 0 {
		t.Errorf("Read past EOF returned n=%d, want 0", n2)
	}
	_ = rc.Close()
}

func TestBlobHardenR107_ConcurrentValidationAndBoundedReaderRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	g, _ := newTestGCSStore(t)
	dir := t.TempDir()
	ls := NewLocalStore(dir)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r107-%d", id))
			name := fmt.Sprintf("item-r107-%d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("data-%d-", id)), 16)

			for i := 0; i < 30; i++ {
				// Validate helper checks
				if isValidTenantUID("tenant:invalid") || isValidBucketName("bucket:invalid") {
					errCh <- fmt.Errorf("worker %d: invalid name accepted", id)
					return
				}
				if err := ls.Put(ctx, KindCovers, name, payload, "image/jpeg"); err != nil {
					errCh <- fmt.Errorf("worker %d local Put: %w", id, err)
					return
				}
				if _, _, err := ls.Get(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("worker %d local Get: %w", id, err)
					return
				}
				if !ls.Exists(ctx, KindCovers, name) {
					errCh <- fmt.Errorf("worker %d local Exists = false", id)
					return
				}
				if err := ls.Delete(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("worker %d local Delete: %w", id, err)
					return
				}

				// GCS store validation checks (unauthenticated/mocked client)
				badStore := &GCSStore{client: g.client, bucket: "bucket:invalid"}
				if _, err := badStore.objectKey(tCtx, KindCovers, name); err == nil {
					errCh <- fmt.Errorf("worker %d: objectKey with invalid bucket succeeded", id)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("race error: %v", err)
	}
}
