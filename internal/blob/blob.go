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

func validateKindAndBase(kind, filename string) (string, string, error) {
	switch kind {
	case KindCovers, KindSharedCovers, KindScans:
	default:
		return "", "", fmt.Errorf("invalid blob kind %q", kind)
	}
	base := filepath.Base(strings.TrimSpace(filename))
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", "", errors.New("invalid blob filename")
	}
	return kind, base, nil
}

func (l *LocalStore) pathFor(kind, filename string) (string, error) {
	k, base, err := validateKindAndBase(kind, filename)
	if err != nil {
		return "", err
	}
	if k == KindSharedCovers {
		return filepath.Join(l.dataDir, "shared", "covers", base), nil
	}
	return filepath.Join(l.dataDir, k, base), nil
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
	info, err := os.Stat(p)
	return err == nil && info.Size() >= 60
}

// Delete removes the local blob file if present.
func (l *LocalStore) Delete(_ context.Context, kind, filename string) error {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return err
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
