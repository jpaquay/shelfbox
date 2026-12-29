package blob

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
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

func validateTenantUID(uid string) error {
	if uid == "." || uid == ".." || strings.Contains(uid, "..") || strings.ContainsAny(uid, `/\%`+" \t") || hasControlChar(uid) {
		return errors.New("invalid tenant user id for blob path")
	}
	return nil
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
	if err := validateTenantUID(uid); err != nil {
		return "", err
	}
	// Put scans under scans/<uid>/<file> so GCS lifecycle prefix "scans/" deletes raw scan photos cleanly after 30 days without affecting covers.
	if k == KindScans {
		return "scans/" + uid + "/" + base, nil
	}
	return "users/" + uid + "/" + k + "/" + base, nil
}

// Put uploads data to the tenant-scoped GCS object key.
func (g *GCSStore) Put(ctx context.Context, kind, filename string, data []byte, contentType string) error {
	if g == nil || g.client == nil {
		return errors.New("gcs store not initialized")
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return err
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = http.DetectContentType(data)
	}
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.client.Bucket(g.bucket).Object(key).NewWriter(writeCtx)
	w.ContentType = contentType
	if _, err := w.Write(data); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	return w.Close()
}

// Get downloads the object bytes and content type from GCS, returning os.ErrNotExist when absent.
func (g *GCSStore) Get(ctx context.Context, kind, filename string) ([]byte, string, error) {
	if g == nil || g.client == nil {
		return nil, "", errors.New("gcs store not initialized")
	}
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

	data, err := io.ReadAll(io.LimitReader(r, maxBlobReadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxBlobReadBytes {
		return nil, "", fmt.Errorf("gcs object %s exceeds %d byte limit", filename, maxBlobReadBytes)
	}
	ct := r.Attrs.ContentType
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

// Stat returns GCS object metadata and ETag without downloading the object payload.
func (g *GCSStore) Stat(ctx context.Context, kind, filename string) (BlobMeta, error) {
	if g == nil || g.client == nil {
		return BlobMeta{}, errors.New("gcs store not initialized")
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return BlobMeta{}, err
	}
	attrs, err := g.client.Bucket(g.bucket).Object(key).Attrs(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return BlobMeta{}, os.ErrNotExist
		}
		return BlobMeta{}, err
	}
	etag := ""
	if len(attrs.MD5) > 0 {
		etag = hex.EncodeToString(attrs.MD5)
	} else if attrs.Etag != "" {
		etag = strings.Trim(attrs.Etag, `"`)
	} else if attrs.Generation != 0 {
		etag = strconv.FormatInt(attrs.Generation, 10)
	}
	return BlobMeta{
		ContentType: attrs.ContentType,
		Size:        attrs.Size,
		ETag:        etag,
	}, nil
}

// OpenReader opens a streaming reader for the GCS object without buffering its entire payload.
func (g *GCSStore) OpenReader(ctx context.Context, kind, filename string) (io.ReadCloser, BlobMeta, error) {
	if g == nil || g.client == nil {
		return nil, BlobMeta{}, errors.New("gcs store not initialized")
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return nil, BlobMeta{}, err
	}
	r, err := g.client.Bucket(g.bucket).Object(key).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, BlobMeta{}, os.ErrNotExist
		}
		return nil, BlobMeta{}, err
	}
	ct := r.Attrs.ContentType
	size := r.Attrs.Size
	if ct != "" {
		return r, BlobMeta{ContentType: ct, Size: size}, nil
	}
	var hdr [512]byte
	n, readErr := io.ReadFull(r, hdr[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		_ = r.Close()
		return nil, BlobMeta{}, readErr
	}
	ct = http.DetectContentType(hdr[:n])
	rc := struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(hdr[:n]), r),
		Closer: r,
	}
	return rc, BlobMeta{ContentType: ct, Size: size}, nil
}

// Exists reports whether the object exists in GCS.
func (g *GCSStore) Exists(ctx context.Context, kind, filename string) bool {
	if g == nil || g.client == nil {
		return false
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return false
	}
	attrs, err := g.client.Bucket(g.bucket).Object(key).Attrs(ctx)
	return err == nil && attrs != nil && attrs.Size >= 60
}

// Delete removes the object from GCS if it exists.
func (g *GCSStore) Delete(ctx context.Context, kind, filename string) error {
	if g == nil || g.client == nil {
		return errors.New("gcs store not initialized")
	}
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
	if g == nil || g.client == nil {
		return nil
	}
	return g.client.Close()
}
