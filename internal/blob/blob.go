package blob

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Media category constants stored by ShelfBox.
const (
	KindCovers       = "covers"
	KindSharedCovers = "shared/covers"
	KindScans        = "scans"

	maxBlobReadBytes   = 32 << 20
	maxBlobWriteBytes  = maxBlobReadBytes
	maxBlobFilenameLen = 200
)

// BlobMeta holds lightweight metadata for a stored blob without buffering its payload.
type BlobMeta struct {
	ContentType string
	Size        int64
	ETag        string
}

// Store abstracts binary cover and bookshelf scan photo persistence across local disk and GCS.
type Store interface {
	Put(ctx context.Context, kind, filename string, data []byte, contentType string) error
	Get(ctx context.Context, kind, filename string) ([]byte, string, error)
	Exists(ctx context.Context, kind, filename string) bool
	Delete(ctx context.Context, kind, filename string) error
	Close() error
}

// StreamStore is an optional extension of Store supporting metadata inspection and streaming reads.
type StreamStore interface {
	Stat(ctx context.Context, kind, filename string) (BlobMeta, error)
	OpenReader(ctx context.Context, kind, filename string) (io.ReadCloser, BlobMeta, error)
}

// LocalStore stores covers and scans under <DataDir>/{covers,scans} with atomic writes.
type LocalStore struct {
	dataDir string
}

// NewLocalStore constructs a filesystem-backed blob Store rooted at dataDir.
func NewLocalStore(dataDir string) *LocalStore {
	return &LocalStore{dataDir: dataDir}
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func checkContext(ctx context.Context) error {
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// boundedReadCloser wraps an io.ReadCloser so callers cannot consume more than remaining bytes,
// even when upstream metadata is missing, negative, spoofed, or the file grows concurrently.
type boundedReadCloser struct {
	r         io.Reader
	c         io.Closer
	remaining int64
	errMsg    string
	exceeded  bool
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.exceeded {
		return 0, errors.New(b.errMsg)
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, errors.New(b.errMsg)
		}
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	if n > 0 {
		b.remaining -= int64(n)
	}
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.c.Close()
}

func validateKindAndBase(kind, filename string) (string, string, error) {
	switch kind {
	case KindCovers, KindSharedCovers, KindScans:
	default:
		return "", "", fmt.Errorf("invalid blob kind %q", kind)
	}
	if !utf8.ValidString(filename) {
		return "", "", errors.New("invalid blob filename")
	}
	// Reject control characters (including C1 controls such as U+0085 NEL) on the raw input
	// before TrimSpace can strip \t, \r, \n, \v, \f, or U+0085.
	for _, r := range filename {
		if unicode.IsControl(r) {
			return "", "", errors.New("invalid blob filename")
		}
	}
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" || strings.ContainsAny(trimmed, `/\`) {
		return "", "", errors.New("invalid blob filename")
	}
	if trimmed == "." || trimmed == ".." || len(trimmed) > maxBlobFilenameLen {
		return "", "", errors.New("invalid blob filename")
	}
	return kind, trimmed, nil
}

func (l *LocalStore) relPath(kind, filename string) (string, error) {
	if l == nil || strings.TrimSpace(l.dataDir) == "" || strings.ContainsRune(l.dataDir, 0) {
		return "", errors.New("blob data dir not configured")
	}
	k, base, err := validateKindAndBase(kind, filename)
	if err != nil {
		return "", err
	}
	if k == KindSharedCovers {
		return filepath.Join("shared", "covers", base), nil
	}
	return filepath.Join(k, base), nil
}

func (l *LocalStore) openRoot() (*os.Root, error) {
	if l == nil || strings.TrimSpace(l.dataDir) == "" || strings.ContainsRune(l.dataDir, 0) {
		return nil, errors.New("blob data dir not configured")
	}
	return os.OpenRoot(l.dataDir)
}

func checkNoSymlinkComponents(root *os.Root, rel string) error {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("blob path contains symlink")
		}
	}
	return nil
}

// openRegularFile rejects symlinks and non-regular files (such as FIFOs) before calling
// root.Open so named pipes cannot block Open, then re-checks the opened fd via f.Stat.
func openRegularFile(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	if err := checkNoSymlinkComponents(root, rel); err != nil {
		return nil, nil, err
	}
	linfo, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("blob path contains symlink")
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, errors.New("blob is not a regular file")
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("blob is not a regular file")
	}
	return f, info, nil
}

func randomTempSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Put writes data atomically to <dataDir>/<kind>/<filename> without following symlinks.
func (l *LocalStore) Put(ctx context.Context, kind, filename string, data []byte, _ string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return err
	}
	if len(data) > maxBlobWriteBytes {
		return fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobWriteBytes)
	}
	if err := os.MkdirAll(l.dataDir, 0o755); err != nil {
		return err
	}
	root, err := l.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()

	if err := checkNoSymlinkComponents(root, rel); err != nil {
		return err
	}
	dir := filepath.Dir(rel)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpRel := filepath.Join(dir, "."+filepath.Base(rel)+".tmp-"+suffix)
	tmpFile, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Get reads the blob bytes and detected content type from local disk, bounded by maxBlobReadBytes.
func (l *LocalStore) Get(ctx context.Context, kind, filename string) ([]byte, string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, "", err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return nil, "", err
	}
	root, err := l.openRoot()
	if err != nil {
		return nil, "", err
	}
	defer root.Close()

	f, info, err := openRegularFile(root, rel)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()

	if info.Size() > maxBlobReadBytes {
		return nil, "", fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBlobReadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxBlobReadBytes {
		return nil, "", fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
	}
	return data, http.DetectContentType(data), nil
}

// Stat returns blob size, sniffed content type, and streaming SHA-256 ETag without buffering the payload.
func (l *LocalStore) Stat(ctx context.Context, kind, filename string) (BlobMeta, error) {
	if err := checkContext(ctx); err != nil {
		return BlobMeta{}, err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return BlobMeta{}, err
	}
	root, err := l.openRoot()
	if err != nil {
		return BlobMeta{}, err
	}
	defer root.Close()

	f, info, err := openRegularFile(root, rel)
	if err != nil {
		return BlobMeta{}, err
	}
	defer f.Close()

	if info.Size() > maxBlobReadBytes {
		return BlobMeta{}, fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
	}
	var hdr [512]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return BlobMeta{}, err
	}
	h := sha256.New()
	_, _ = h.Write(hdr[:n])
	restLimit := int64(maxBlobReadBytes - n)
	copied, err := io.Copy(h, io.LimitReader(f, restLimit+1))
	if err != nil {
		return BlobMeta{}, err
	}
	if copied > restLimit {
		return BlobMeta{}, fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
	}
	return BlobMeta{
		ContentType: http.DetectContentType(hdr[:n]),
		Size:        int64(n) + copied,
		ETag:        hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// OpenReader opens a streaming reader for the local blob without buffering the entire file.
func (l *LocalStore) OpenReader(ctx context.Context, kind, filename string) (io.ReadCloser, BlobMeta, error) {
	if err := checkContext(ctx); err != nil {
		return nil, BlobMeta{}, err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	root, err := l.openRoot()
	if err != nil {
		return nil, BlobMeta{}, err
	}
	defer root.Close()

	f, info, err := openRegularFile(root, rel)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	if info.Size() > maxBlobReadBytes {
		_ = f.Close()
		return nil, BlobMeta{}, fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
	}
	var hdr [512]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = f.Close()
		return nil, BlobMeta{}, err
	}
	meta := BlobMeta{
		ContentType: http.DetectContentType(hdr[:n]),
		Size:        info.Size(),
	}
	rc := &boundedReadCloser{
		r:         io.MultiReader(bytes.NewReader(hdr[:n]), f),
		c:         f,
		remaining: maxBlobReadBytes,
		errMsg:    fmt.Sprintf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes),
	}
	return rc, meta, nil
}

// Exists checks whether the local blob file exists as a regular file with non-trivial size.
func (l *LocalStore) Exists(ctx context.Context, kind, filename string) bool {
	if checkContext(ctx) != nil {
		return false
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return false
	}
	root, err := l.openRoot()
	if err != nil {
		return false
	}
	defer root.Close()

	if err := checkNoSymlinkComponents(root, rel); err != nil {
		return false
	}
	info, err := root.Lstat(rel)
	return err == nil && info.Mode().IsRegular() && info.Size() >= 60
}

// Delete removes the local blob file if present.
func (l *LocalStore) Delete(ctx context.Context, kind, filename string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return err
	}
	root, err := l.openRoot()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()

	if err := checkNoSymlinkComponents(root, rel); err != nil {
		return err
	}
	err = root.Remove(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Close is a no-op for LocalStore.
func (l *LocalStore) Close() error {
	return nil
}
