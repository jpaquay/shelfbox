package blob

import (
	"context"
	"errors"
	"fmt"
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
)

// Store abstracts binary cover and bookshelf scan photo persistence across local disk and GCS.
type Store interface {
	Put(ctx context.Context, kind, filename string, data []byte, contentType string) error
	Get(ctx context.Context, kind, filename string) ([]byte, string, error)
	Exists(ctx context.Context, kind, filename string) bool
	Delete(ctx context.Context, kind, filename string) error
	Close() error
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
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Get reads the blob bytes and detected content type from local disk.
func (l *LocalStore) Get(_ context.Context, kind, filename string) ([]byte, string, error) {
	p, err := l.pathFor(kind, filename)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, "", err
	}
	return data, http.DetectContentType(data), nil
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
