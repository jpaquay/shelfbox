package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Media category constants stored by ShelfBox.
const (
	KindCovers       = "covers"
	KindSharedCovers = "shared/covers"
	KindScans        = "scans"

	maxBlobReadBytes = 32 << 20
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

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateKindAndBase(kind, filename string) (string, string, error) {
	switch kind {
	case KindCovers, KindSharedCovers, KindScans:
	default:
		return "", "", fmt.Errorf("invalid blob kind %q", kind)
	}
	trimmed := strings.TrimSpace(filename)
	if trimmed == "" || hasControlChar(trimmed) {
		return "", "", errors.New("invalid blob filename")
	}
	base := filepath.Base(trimmed)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", "", errors.New("invalid blob filename")
	}
	return kind, base, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func (l *LocalStore) pathFor(kind, filename string) (string, error) {
	if l == nil || strings.TrimSpace(l.dataDir) == "" {
		return "", errors.New("local blob store dataDir is not configured")
	}
	k, base, err := validateKindAndBase(kind, filename)
	if err != nil {
		return "", err
	}
	rootDir := filepath.Clean(l.dataDir)
	var dir string
	if k == KindSharedCovers {
		dir = filepath.Join(rootDir, "shared", "covers")
	} else {
		dir = filepath.Join(rootDir, k)
	}
	dest := filepath.Join(dir, base)
	if !isWithinDir(rootDir, dest) {
		return "", errors.New("blob path escapes storage root")
	}
	// If the storage root exists, reject symlinked subdirectories escaping rootDir.
	if resolvedRoot, err := filepath.EvalSymlinks(rootDir); err == nil {
		cur := dir
		for {
			resolvedCur, rErr := filepath.EvalSymlinks(cur)
			if rErr == nil {
				if !isWithinDir(resolvedRoot, resolvedCur) {
					return "", errors.New("blob path resolves outside storage root")
				}
				break
			}
			if !errors.Is(rErr, os.ErrNotExist) {
				return "", rErr
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return dest, nil
}

func rejectSymlinkOrNonRegular(p string) (os.FileInfo, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("refusing to access symlinked blob")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("refusing to access non-regular blob")
	}
	return info, nil
}

// Put writes data atomically to <dataDir>/<kind>/<filename>.
func (l *LocalStore) Put(_ context.Context, kind, filename string, data []byte, _ string) error {
	dest, err := l.pathFor(kind, filename)
	if err != nil {
		return err
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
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
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Get reads the blob bytes and detected content type from local disk, bounded by maxBlobReadBytes.
func (l *LocalStore) Get(_ context.Context, kind, filename string) ([]byte, string, error) {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := rejectSymlinkOrNonRegular(p); err != nil {
		return nil, "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBlobReadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxBlobReadBytes {
		return nil, "", fmt.Errorf("blob %s exceeds %d byte limit", filename, maxBlobReadBytes)
	}
	return data, http.DetectContentType(data), nil
}

// Stat returns blob size, sniffed content type, and streaming SHA-256 ETag without buffering the payload.
func (l *LocalStore) Stat(_ context.Context, kind, filename string) (BlobMeta, error) {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return BlobMeta{}, err
	}
	if _, err := rejectSymlinkOrNonRegular(p); err != nil {
		return BlobMeta{}, err
	}
	f, err := os.Open(p)
	if err != nil {
		return BlobMeta{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return BlobMeta{}, err
	}
	var hdr [512]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return BlobMeta{}, err
	}
	h := sha256.New()
	_, _ = h.Write(hdr[:n])
	if _, err := io.Copy(h, f); err != nil {
		return BlobMeta{}, err
	}
	return BlobMeta{
		ContentType: http.DetectContentType(hdr[:n]),
		Size:        info.Size(),
		ETag:        hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// OpenReader opens a streaming reader for the local blob without buffering the entire file.
func (l *LocalStore) OpenReader(_ context.Context, kind, filename string) (io.ReadCloser, BlobMeta, error) {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	if _, err := rejectSymlinkOrNonRegular(p); err != nil {
		return nil, BlobMeta{}, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, BlobMeta{}, err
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
	rc := struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(hdr[:n]), f),
		Closer: f,
	}
	return rc, meta, nil
}

// Exists checks whether the local blob file exists and has non-zero size.
func (l *LocalStore) Exists(_ context.Context, kind, filename string) bool {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return false
	}
	info, err := rejectSymlinkOrNonRegular(p)
	return err == nil && info.Size() >= 60
}

// Delete removes the local blob file if present.
func (l *LocalStore) Delete(_ context.Context, kind, filename string) error {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return err
	}
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to delete symlinked blob")
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Close is a no-op for LocalStore.
func (l *LocalStore) Close() error {
	return nil
}
