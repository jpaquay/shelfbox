package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r102ScriptRead struct {
	data []byte
	err  error
}

type r102ScriptReadCloser struct {
	reads  []r102ScriptRead
	idx    int
	closed bool
}

func (s *r102ScriptReadCloser) Read(p []byte) (int, error) {
	if s.idx >= len(s.reads) {
		return 0, io.EOF
	}
	step := s.reads[s.idx]
	s.idx++
	n := copy(p, step.data)
	return n, step.err
}

func (s *r102ScriptReadCloser) Close() error {
	s.closed = true
	return nil
}

func TestBlobHardenR102_GCSRejectsColonAndEqualsTenantUIDDelimiters(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()

	badUIDs := []string{
		"tenant:copy",
		"tenant:r102",
		":tenant",
		"tenant:",
		"tenant=1",
		"tenant=alt",
		"=tenant",
		"tenant=",
	}
	for _, uid := range badUIDs {
		if isValidTenantUID(uid) {
			t.Errorf("isValidTenantUID(%q) = true, want false", uid)
		}
		tCtx := db.WithUserID(ctx, uid)
		for _, kind := range []string{KindCovers, KindScans} {
			if _, err := g.objectKey(tCtx, kind, "item-r102.bin"); err == nil || !strings.Contains(err.Error(), "invalid tenant user id") {
				t.Errorf("objectKey(uid=%q, kind=%q) = %v, want invalid tenant user id", uid, kind, err)
			}
			if err := g.Put(tCtx, kind, "item-r102.bin", []byte("dummy-r102-payload"), "application/octet-stream"); err == nil {
				t.Errorf("Put(uid=%q, kind=%q) succeeded, want error", uid, kind)
			}
			if _, _, err := g.Get(tCtx, kind, "item-r102.bin"); err == nil {
				t.Errorf("Get(uid=%q, kind=%q) succeeded, want error", uid, kind)
			}
			if _, err := g.Stat(tCtx, kind, "item-r102.bin"); err == nil {
				t.Errorf("Stat(uid=%q, kind=%q) succeeded, want error", uid, kind)
			}
			if rc, _, err := g.OpenReader(tCtx, kind, "item-r102.bin"); err == nil {
				_ = rc.Close()
				t.Errorf("OpenReader(uid=%q, kind=%q) succeeded, want error", uid, kind)
			}
			if g.Exists(tCtx, kind, "item-r102.bin") {
				t.Errorf("Exists(uid=%q, kind=%q) = true, want false", uid, kind)
			}
			if err := g.Delete(tCtx, kind, "item-r102.bin"); err == nil {
				t.Errorf("Delete(uid=%q, kind=%q) succeeded, want error", uid, kind)
			}
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected tenant UID delimiters, got %d", tr.reqs.Load()-before)
	}

	// Standard valid tenant UIDs remain accepted.
	for _, okUID := range []string{"u", "tenant-r102", "tenant_01.ok"} {
		if !isValidTenantUID(okUID) {
			t.Errorf("isValidTenantUID(%q) = false, want true", okUID)
		}
	}

	// Shared covers bypass tenant UID scoping and still succeed.
	sharedCtx := db.WithUserID(ctx, "tenant:ignored")
	key, err := g.objectKey(sharedCtx, KindSharedCovers, "shared-r102.bin")
	if err != nil || key != "shared/covers/shared-r102.bin" {
		t.Fatalf("objectKey(shared) = (%q, %v), want (shared/covers/shared-r102.bin, nil)", key, err)
	}
}

func TestBlobHardenR102_BoundedReadCloserEdgeCases(t *testing.T) {
	t.Run("zero-length read does not consume quota or probe", func(t *testing.T) {
		src := &r102ScriptReadCloser{
			reads: []r102ScriptRead{{data: []byte("abc"), err: io.EOF}},
		}
		brc := &boundedReadCloser{r: src, c: src, remaining: 3, errMsg: "limit exceeded"}
		n, err := brc.Read(nil)
		if n != 0 || err != nil {
			t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}
		if src.idx != 0 {
			t.Fatalf("Read(nil) unexpectedly touched underlying reader (idx=%d)", src.idx)
		}
		got, err := io.ReadAll(brc)
		if err != nil || string(got) != "abc" {
			t.Fatalf("ReadAll = (%q, %v), want (abc, nil)", got, err)
		}
		if err := brc.Close(); err != nil || !src.closed {
			t.Fatalf("Close = %v, closed=%v", err, src.closed)
		}
	})

	t.Run("probe returning byte with io.EOF triggers sticky overflow error", func(t *testing.T) {
		src := &r102ScriptReadCloser{
			reads: []r102ScriptRead{
				{data: []byte("1234"), err: nil},
				{data: []byte("5"), err: io.EOF},
			},
		}
		brc := &boundedReadCloser{r: src, c: src, remaining: 4, errMsg: "limit exceeded"}
		buf := make([]byte, 8)
		n, err := brc.Read(buf)
		if err != nil || string(buf[:n]) != "1234" {
			t.Fatalf("first Read = (%q, %v), want (1234, nil)", buf[:n], err)
		}
		n, err = brc.Read(buf)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "limit exceeded") {
			t.Fatalf("probe Read = (%d, %v), want limit exceeded error", n, err)
		}
		// Subsequent reads remain failed with the same overflow error.
		n, err = brc.Read(buf)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "limit exceeded") {
			t.Fatalf("sticky Read = (%d, %v), want limit exceeded error", n, err)
		}
	})

	t.Run("probe stalling with zero bytes returns 0 nil before clean EOF", func(t *testing.T) {
		src := &r102ScriptReadCloser{
			reads: []r102ScriptRead{
				{data: nil, err: nil},
				{data: nil, err: io.EOF},
			},
		}
		brc := &boundedReadCloser{r: src, c: src, remaining: 0, errMsg: "limit exceeded"}
		buf := make([]byte, 4)
		if n, err := brc.Read(buf); n != 0 || err != nil {
			t.Fatalf("stalled probe = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := brc.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("EOF probe = (%d, %v), want (0, EOF)", n, err)
		}
		if n, err := brc.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("sticky EOF = (%d, %v), want (0, EOF)", n, err)
		}
	})
}

func TestBlobHardenR102_ConcurrentTenantDelimiterAndScansRace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	g, tr := newTestGCSStore(t)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			okCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r102-%02d", id))
			badColonCtx := db.WithUserID(ctx, fmt.Sprintf("tenant:bad-%02d", id))
			badEqCtx := db.WithUserID(ctx, fmt.Sprintf("tenant=bad-%02d", id))
			name := fmt.Sprintf("scan-r102-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r102-%02d-", id)), 8)

			for i := 0; i < 20; i++ {
				if isValidTenantUID("tenant:bad") || isValidTenantUID("tenant=bad") {
					errCh <- fmt.Errorf("worker %d: delimiter tenant UID accepted", id)
					return
				}
				if err := g.Put(badColonCtx, KindScans, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: colon tenant UID Put succeeded", id)
					return
				}
				if err := g.Put(badEqCtx, KindCovers, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: equals tenant UID Put succeeded", id)
					return
				}
				if err := ls.Put(okCtx, KindScans, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: local Put: %w", id, err)
					return
				}
				if err := g.Put(okCtx, KindScans, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: gcs Put: %w", id, err)
					return
				}
				if got, _, err := ls.Get(okCtx, KindScans, name); err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("worker %d: local Get mismatch (err=%v)", id, err)
					return
				}
				if got, _, err := g.Get(okCtx, KindScans, name); err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("worker %d: gcs Get mismatch (err=%v)", id, err)
					return
				}
				if i%3 == 0 {
					_ = ls.Delete(okCtx, KindScans, name)
					_ = g.Delete(okCtx, KindScans, name)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if tr.reqs.Load() == 0 {
		t.Fatal("expected valid GCS requests to be processed")
	}
}
