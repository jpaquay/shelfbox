package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/jpaquay/shelfbox/internal/db"
)

// GCSStore persists tenant-scoped covers and scan photos in a Google Cloud Storage bucket.
type GCSStore struct {
	client *storage.Client
	bucket string
}

// NewGCSStore opens a Cloud Storage client targeting bucketName.
func NewGCSStore(ctx context.Context, bucketName string) (*GCSStore, error) {
	bucketName = strings.TrimSpace(bucketName)
	if bucketName == "" {
		return nil, errors.New("GCS_BUCKET is required")
	}
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("create gcs client: %w", err)
	}
	return &GCSStore{
		client: client,
		bucket: bucketName,
	}, nil
}

func (g *GCSStore) objectKey(ctx context.Context, kind, filename string) (string, error) {
	k, base, err := validateKindAndBase(kind, filename)
	if err != nil {
		return "", err
	}
	if k == KindSharedCovers {
		return "shared/covers/" + base, nil
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" || uid == db.DefaultUserID {
		return k + "/" + base, nil
	}
	// Put scans under scans/<uid>/<file> so GCS lifecycle prefix "scans/" deletes raw scan photos cleanly after 30 days without affecting covers.
	if k == KindScans {
		return "scans/" + uid + "/" + base, nil
	}
	return "users/" + uid + "/" + k + "/" + base, nil
}

// Put uploads data to the tenant-scoped GCS object key.
func (g *GCSStore) Put(ctx context.Context, kind, filename string, data []byte, contentType string) error {
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return err
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = http.DetectContentType(data)
	}
	w := g.client.Bucket(g.bucket).Object(key).NewWriter(ctx)
	w.ContentType = contentType
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

// Get downloads the object bytes and content type from GCS, returning os.ErrNotExist when absent.
func (g *GCSStore) Get(ctx context.Context, kind, filename string) ([]byte, string, error) {
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return nil, "", err
	}
	r, err := g.client.Bucket(g.bucket).Object(key).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, "", os.ErrNotExist
		}
		return nil, "", err
	}
	defer r.Close()

	data, err := io.ReadAll(io.LimitReader(r, 25<<20))
	if err != nil {
		return nil, "", err
	}
	ct := r.Attrs.ContentType
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

// Exists reports whether the object exists in GCS.
func (g *GCSStore) Exists(ctx context.Context, kind, filename string) bool {
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return false
	}
	attrs, err := g.client.Bucket(g.bucket).Object(key).Attrs(ctx)
	return err == nil && attrs != nil && attrs.Size >= 60
}

// Delete removes the object from GCS if it exists.
func (g *GCSStore) Delete(ctx context.Context, kind, filename string) error {
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return err
	}
	err = g.client.Bucket(g.bucket).Object(key).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}

// Close closes the underlying GCS client.
func (g *GCSStore) Close() error {
	return g.client.Close()
}
