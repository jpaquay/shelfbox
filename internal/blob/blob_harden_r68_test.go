package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"testing"
)

func TestBlobHardenR68_LocalStoreStatSmallAndBoundaryPayloads(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	ctx := context.Background()

	sizes := []int{0, 1, 77, 511, 512, 513, 1024}
	for _, sz := range sizes {
		name := fmt.Sprintf("stat-r68-%d.bin", sz)
		payload := bytes.Repeat([]byte("r68-"), (sz/4)+1)[:sz]
		wantSum := sha256.Sum256(payload)
		wantETag := hex.EncodeToString(wantSum[:])

		if err := ls.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
			t.Fatalf("Put(%d): %v", sz, err)
		}
		meta, err := ls.Stat(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Stat(%d): %v", sz, err)
		}
		if meta.Size != int64(sz) || meta.ETag != wantETag {
			t.Fatalf("Stat(%d) = (size=%d, etag=%s), want (size=%d, etag=%s)", sz, meta.Size, meta.ETag, sz, wantETag)
		}
		rc, rmeta, err := ls.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%d): %v", sz, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, payload) || rmeta.Size != int64(sz) {
			t.Fatalf("OpenReader(%d) = (len=%d, metaSize=%d, err=%v), want %d", sz, len(got), rmeta.Size, rErr, sz)
		}
	}
}

func TestBlobHardenR68_ConcurrentMultiKindStatAndStreamRace(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	ctx := context.Background()
	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			kind := kinds[id%len(kinds)]
			name := fmt.Sprintf("stream-r68-%d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r68-%d-", id)), 48)
			wantSum := sha256.Sum256(payload)
			wantETag := hex.EncodeToString(wantSum[:])

			for i := 0; i < 15; i++ {
				if err := ls.Put(ctx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- err
					return
				}
				meta, err := ls.Stat(ctx, kind, name)
				if err != nil || meta.Size != int64(len(payload)) || meta.ETag != wantETag {
					errCh <- fmt.Errorf("Stat mismatch: meta=%+v err=%v", meta, err)
					return
				}
				rc, _, err := ls.OpenReader(ctx, kind, name)
				if err != nil {
					errCh <- err
					return
				}
				got, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("OpenReader mismatch: len=%d err=%v", len(got), rErr)
					return
				}
				if i%3 == 0 {
					if err := ls.Delete(ctx, kind, name); err != nil {
						errCh <- err
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
