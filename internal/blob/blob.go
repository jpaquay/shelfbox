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
	"sync/atomic"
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

// CleanKind sanitizes and validates a blob kind string.
func CleanKind(kind string) (string, error) {
	switch kind {
	case KindCovers, KindSharedCovers, KindScans:
		return kind, nil
	default:
		return "", fmt.Errorf("invalid blob kind: %q", kind)
	}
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
	eof       bool
	closed    atomic.Bool
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.closed.Load() {
		return 0, os.ErrClosed
	}
	if b.exceeded {
		return 0, errors.New(b.errMsg)
	}
	if b.eof {
		return 0, io.EOF
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, errors.New(b.errMsg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				b.eof = true
			}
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
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	return n, err
}

func (b *boundedReadCloser) Close() error {
	b.closed.Store(true)
	return b.c.Close()
}

func isUnsafeControlOrFormat(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func isUnsafeControlFormatOrNonASCIISpace(r rune) bool {
	return isUnsafeControlOrFormat(r) || (unicode.IsSpace(r) && r != ' ')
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
	// Reject control, format/bidi-override, line/paragraph separator, and non-ASCII
	// whitespace characters on the raw input before TrimSpace can strip them.
	for _, r := range filename {
		if isUnsafeControlFormatOrNonASCIISpace(r) {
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
	if l == nil || strings.TrimSpace(l.dataDir) == "" || !utf8.ValidString(l.dataDir) || strings.ContainsFunc(l.dataDir, isUnsafeControlFormatOrNonASCIISpace) {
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
	return putFileAtomicAt(ctx, l.dataDir, rel, data)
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

	f, info, err := openRegularFileAt(l.dataDir, rel)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()

	if info.Size() < 0 {
		return nil, "", fmt.Errorf("invalid blob %s size %d", filepath.Base(rel), info.Size())
	}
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

	f, info, err := openRegularFileAt(l.dataDir, rel)
	if err != nil {
		return BlobMeta{}, err
	}
	defer f.Close()

	if info.Size() < 0 {
		return BlobMeta{}, fmt.Errorf("invalid blob %s size %d", filepath.Base(rel), info.Size())
	}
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
	var copied int64
	if err == nil {
		restLimit := int64(maxBlobReadBytes - n)
		copied, err = io.Copy(h, io.LimitReader(f, restLimit+1))
		if err != nil {
			return BlobMeta{}, err
		}
		if copied > restLimit {
			return BlobMeta{}, fmt.Errorf("blob %s exceeds %d byte limit", filepath.Base(rel), maxBlobReadBytes)
		}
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

	f, info, err := openRegularFileAt(l.dataDir, rel)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	if info.Size() < 0 {
		_ = f.Close()
		return nil, BlobMeta{}, fmt.Errorf("invalid blob %s size %d", filepath.Base(rel), info.Size())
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
	var bodyReader io.Reader = bytes.NewReader(hdr[:n])
	if err == nil {
		bodyReader = io.MultiReader(bodyReader, f)
	}
	rc := &boundedReadCloser{
		r:         bodyReader,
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
	f, info, err := openRegularFileAt(l.dataDir, rel)
	if err != nil {
		return false
	}
	_ = f.Close()
	return info.Mode().IsRegular() && info.Size() >= 60 && info.Size() <= maxBlobReadBytes
}

// Delete removes the local blob file if present without following symlinks.
func (l *LocalStore) Delete(ctx context.Context, kind, filename string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	rel, err := l.relPath(kind, filename)
	if err != nil {
		return err
	}
	return removeRegularFileAt(l.dataDir, rel)
}

// Close is a no-op for LocalStore.
func (l *LocalStore) Close() error {
	return nil
}
