package blob

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"cloud.google.com/go/storage"
	"github.com/jpaquay/shelfbox/internal/db"
)

// GCSStore persists tenant-scoped covers and scan photos in a Google Cloud Storage bucket.
type GCSStore struct {
	client           *storage.Client
	bucket           string
	RequireTenantUID bool
}

func isValidBucketName(name string) bool {
	if len(name) < 3 || len(name) > 222 || !utf8.ValidString(name) {
		return false
	}
	if strings.Contains(name, "..") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return false
	}
	if strings.ContainsAny(name, `/\?#@%&;:=`) {
		return false
	}
	for _, r := range name {
		if isUnsafeControlOrFormat(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// NewGCSStore opens a Cloud Storage client targeting bucketName.
func NewGCSStore(ctx context.Context, bucketName string) (*GCSStore, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rawBucketName := bucketName
	bucketName = strings.TrimSpace(bucketName)
	if bucketName == "" {
		return nil, errors.New("GCS_BUCKET is required")
	}
	if !isValidBucketName(bucketName) || strings.ContainsFunc(rawBucketName, isUnsafeControlFormatOrNonASCIISpace) {
		return nil, errors.New("invalid GCS_BUCKET name")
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

func isValidTenantUID(uid string) bool {
	if len(uid) == 0 || len(uid) > 128 || !utf8.ValidString(uid) || uid == "." || uid == ".." || strings.Contains(uid, "..") {
		return false
	}
	if strings.ContainsAny(uid, `/\?#@%&;:=`) {
		return false
	}
	for _, r := range uid {
		if isUnsafeControlOrFormat(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func (g *GCSStore) objectKey(ctx context.Context, kind, filename string) (string, error) {
	if g == nil {
		return "", errors.New("gcs store not initialized")
	}
	if !isValidBucketName(g.bucket) {
		return "", errors.New("invalid GCS_BUCKET name")
	}
	k, base, err := validateKindAndBase(kind, filename)
	if err != nil {
		return "", err
	}
	if k == KindSharedCovers {
		return "shared/covers/" + base, nil
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" || uid == db.DefaultUserID {
		if g.RequireTenantUID {
			return "", errors.New("tenant user id is required")
		}
		return k + "/" + base, nil
	}
	if !isValidTenantUID(uid) {
		return "", errors.New("invalid tenant user id")
	}
	// Put scans under scans/<uid>/<file> so GCS lifecycle prefix "scans/" deletes raw scan photos cleanly after 30 days without affecting covers.
	if k == KindScans {
		return "scans/" + uid + "/" + base, nil
	}
	return "users/" + uid + "/" + k + "/" + base, nil
}

// Put uploads data to the tenant-scoped GCS object key.
func (g *GCSStore) Put(ctx context.Context, kind, filename string, data []byte, contentType string) error {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if g == nil || g.client == nil {
		return errors.New("gcs store not initialized")
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return err
	}
	if len(data) > maxBlobWriteBytes {
		return fmt.Errorf("gcs object %s exceeds %d byte limit", key, maxBlobWriteBytes)
	}
	if contentType != "" && !isValidGCSContentType(contentType) {
		return errors.New("invalid blob content type")
	}
	if contentType = strings.TrimSpace(contentType); contentType == "" {
		contentType = http.DetectContentType(data)
	}
	putCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.client.Bucket(g.bucket).Object(key).NewWriter(putCtx)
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
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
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

	// GCS uses -1 for unknown/chunked length; reject any other negative size.
	if r.Attrs.Size < -1 {
		return nil, "", fmt.Errorf("invalid gcs object %s size %d", key, r.Attrs.Size)
	}
	if r.Attrs.Size > maxBlobReadBytes {
		return nil, "", fmt.Errorf("gcs object %s exceeds %d byte limit", key, maxBlobReadBytes)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBlobReadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxBlobReadBytes {
		return nil, "", fmt.Errorf("gcs object %s exceeds %d byte limit", key, maxBlobReadBytes)
	}
	ct := sanitizeGCSContentType(r.Attrs.ContentType)
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

// Stat returns GCS object metadata and ETag without downloading the object payload.
func (g *GCSStore) Stat(ctx context.Context, kind, filename string) (BlobMeta, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return BlobMeta{}, err
	}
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
	if attrs == nil {
		return BlobMeta{}, os.ErrNotExist
	}
	if attrs.Size < 0 {
		return BlobMeta{}, fmt.Errorf("invalid gcs object %s size %d", key, attrs.Size)
	}
	if attrs.Size > maxBlobReadBytes {
		return BlobMeta{}, fmt.Errorf("gcs object %s exceeds %d byte limit", key, maxBlobReadBytes)
	}
	etag := ""
	if len(attrs.MD5) > 0 {
		etag = hex.EncodeToString(attrs.MD5)
	} else if sanitized := sanitizeGCSETag(attrs.Etag); sanitized != "" {
		etag = sanitized
	} else if attrs.Generation > 0 {
		etag = strconv.FormatInt(attrs.Generation, 10)
	}
	return BlobMeta{
		ContentType: sanitizeGCSContentType(attrs.ContentType),
		Size:        attrs.Size,
		ETag:        etag,
	}, nil
}

// OpenReader opens a streaming reader for the GCS object without buffering its entire payload.
func (g *GCSStore) OpenReader(ctx context.Context, kind, filename string) (io.ReadCloser, BlobMeta, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, BlobMeta{}, err
	}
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
	ct := sanitizeGCSContentType(r.Attrs.ContentType)
	size := r.Attrs.Size
	if size < -1 {
		_ = r.Close()
		return nil, BlobMeta{}, fmt.Errorf("invalid gcs object %s size %d", key, size)
	}
	limitMsg := fmt.Sprintf("gcs object %s exceeds %d byte limit", key, maxBlobReadBytes)
	if size > maxBlobReadBytes {
		_ = r.Close()
		return nil, BlobMeta{}, errors.New(limitMsg)
	}
	if ct != "" {
		rc := &boundedReadCloser{
			r:         r,
			c:         r,
			remaining: maxBlobReadBytes,
			errMsg:    limitMsg,
		}
		return rc, BlobMeta{ContentType: ct, Size: size}, nil
	}
	var hdr [512]byte
	n, readErr := io.ReadFull(r, hdr[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		_ = r.Close()
		return nil, BlobMeta{}, readErr
	}
	ct = http.DetectContentType(hdr[:n])
	var bodyReader io.Reader = bytes.NewReader(hdr[:n])
	if readErr == nil {
		bodyReader = io.MultiReader(bodyReader, r)
	}
	rc := &boundedReadCloser{
		r:         bodyReader,
		c:         r,
		remaining: maxBlobReadBytes,
		errMsg:    limitMsg,
	}
	return rc, BlobMeta{ContentType: ct, Size: size}, nil
}

// Exists reports whether the object exists in GCS.
func (g *GCSStore) Exists(ctx context.Context, kind, filename string) bool {
	ctx = normalizeContext(ctx)
	if ctx.Err() != nil {
		return false
	}
	if g == nil || g.client == nil {
		return false
	}
	key, err := g.objectKey(ctx, kind, filename)
	if err != nil {
		return false
	}
	attrs, err := g.client.Bucket(g.bucket).Object(key).Attrs(ctx)
	return err == nil && attrs != nil && attrs.Size >= 60 && attrs.Size <= maxBlobReadBytes
}

// Delete removes the object from GCS if it exists.
func (g *GCSStore) Delete(ctx context.Context, kind, filename string) error {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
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

func isValidGCSContentType(ct string) bool {
	if ct == "" || len(ct) > 256 || !utf8.ValidString(ct) {
		return false
	}
	for _, r := range ct {
		if isUnsafeControlOrFormat(r) || (unicode.IsSpace(r) && r != ' ') {
			return false
		}
	}
	trimmed := strings.TrimSpace(ct)
	if trimmed == "" {
		return true
	}
	// Preserve R3's 256-char token boundary while rejecting malformed media types,
	// embedded separators, parameters without a type, or extra slashes/commas.
	_, _, err := mime.ParseMediaType(trimmed)
	return err == nil
}

func sanitizeGCSETag(raw string) string {
	if raw == "" || len(raw) > 256 || !utf8.ValidString(raw) {
		return ""
	}
	for _, r := range raw {
		if isUnsafeControlOrFormat(r) || (unicode.IsSpace(r) && r != ' ') {
			return ""
		}
	}
	etag := strings.TrimSpace(raw)
	if strings.HasPrefix(etag, `"`) && strings.HasSuffix(etag, `"`) && len(etag) >= 2 {
		etag = etag[1 : len(etag)-1]
	}
	if etag == "" || strings.ContainsAny(etag, `"\ ,;`) {
		return ""
	}
	for _, r := range etag {
		if r < 0x21 || r > 0x7e {
			return ""
		}
	}
	return etag
}

func sanitizeGCSContentType(ct string) string {
	// Validate before TrimSpace so control characters like \u0085 (NEL) or \r/\n
	// cannot be stripped away into an apparently valid content type.
	if !isValidGCSContentType(ct) {
		return ""
	}
	return strings.TrimSpace(ct)
}

// Close closes the underlying GCS client.
func (g *GCSStore) Close() error {
	if g == nil || g.client == nil {
		return nil
	}
	return g.client.Close()
}
