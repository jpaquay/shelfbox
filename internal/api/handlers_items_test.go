package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

// nonStreamBlobStore implements blob.Store without blob.StreamStore to cover fallback branches.
type nonStreamBlobStore struct {
	data map[string]struct {
		body []byte
		ct   string
	}
	deleted []string
}

func newNonStreamBlobStore() *nonStreamBlobStore {
	return &nonStreamBlobStore{
		data: make(map[string]struct {
			body []byte
			ct   string
		}),
	}
}

func (n *nonStreamBlobStore) Put(_ context.Context, kind, name string, data []byte, contentType string) error {
	cp := append([]byte(nil), data...)
	n.data[kind+"/"+name] = struct {
		body []byte
		ct   string
	}{body: cp, ct: contentType}
	return nil
}

func (n *nonStreamBlobStore) Get(_ context.Context, kind, name string) ([]byte, string, error) {
	e, ok := n.data[kind+"/"+name]
	if !ok {
		return nil, "", errors.New("not found")
	}
	return e.body, e.ct, nil
}

func (n *nonStreamBlobStore) Delete(_ context.Context, kind, name string) error {
	n.deleted = append(n.deleted, kind+"/"+name)
	delete(n.data, kind+"/"+name)
	return nil
}

func (n *nonStreamBlobStore) Exists(_ context.Context, kind, name string) bool {
	_, ok := n.data[kind+"/"+name]
	return ok
}

func (n *nonStreamBlobStore) Close() error { return nil }

func encodeImage(t *testing.T, w, h int, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	var err error
	switch format {
	case "jpeg":
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	case "png":
		err = png.Encode(&buf, img)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	default:
		t.Fatalf("unsupported format %s", format)
	}
	if err != nil {
		t.Fatalf("encode %s: %v", format, err)
	}
	return buf.Bytes()
}

func newCoverUploadRequest(t *testing.T, itemID, fieldName, filename string, payload []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if fieldName != "" {
		fw, err := mw.CreateFormFile(fieldName, filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(payload)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/items/"+itemID+"/cover", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("id", itemID)
	return req
}

func TestValidateItemInputBoundsAndCoverURL(t *testing.T) {
	tooManyLabels := make([]string, maxItemLabels+1)
	for i := range tooManyLabels {
		tooManyLabels[i] = "lbl"
	}

	cases := []struct {
		name    string
		in      db.ItemInput
		wantErr string
	}{
		{"valid minimal", db.ItemInput{Title: "OK"}, ""},
		{"valid https cover URL", db.ItemInput{Title: "OK", CoverSourceURL: "https://example.com/c.jpg"}, ""},
		{"title too long", db.ItemInput{Title: strings.Repeat("a", maxItemTitleLen+1)}, "title"},
		{"subtitle too long", db.ItemInput{Subtitle: strings.Repeat("a", maxItemTitleLen+1)}, "subtitle"},
		{"item_type too long", db.ItemInput{ItemType: strings.Repeat("a", maxItemShortFieldLen+1)}, "item_type"},
		{"series_name too long", db.ItemInput{SeriesName: strings.Repeat("a", 301)}, "series_name"},
		{"volume_number too long", db.ItemInput{VolumeNumber: strings.Repeat("1", maxItemShortFieldLen+1)}, "volume_number"},
		{"authors too long", db.ItemInput{Authors: strings.Repeat("a", maxItemTextLen+1)}, "authors"},
		{"illustrators too long", db.ItemInput{Illustrators: strings.Repeat("a", maxItemTextLen+1)}, "illustrators"},
		{"publisher too long", db.ItemInput{Publisher: strings.Repeat("a", 301)}, "publisher"},
		{"isbn10 too long", db.ItemInput{ISBN10: strings.Repeat("0", maxItemCodeLen+1)}, "isbn"},
		{"isbn13 too long", db.ItemInput{ISBN13: strings.Repeat("9", maxItemCodeLen+1)}, "isbn"},
		{"language too long", db.ItemInput{Language: strings.Repeat("e", maxItemCodeLen+1)}, "language"},
		{"summary too long", db.ItemInput{Summary: strings.Repeat("s", maxItemLongTextLen+1)}, "summary"},
		{"notes too long", db.ItemInput{Notes: strings.Repeat("n", maxItemLongTextLen+1)}, "notes"},
		{"reading_status too long", db.ItemInput{ReadingStatus: strings.Repeat("r", maxItemShortFieldLen+1)}, "reading_status"},
		{"enrich_status too long", db.ItemInput{EnrichStatus: strings.Repeat("e", maxItemShortFieldLen+1)}, "enrich_status"},
		{"loaned_to too long", db.ItemInput{LoanedTo: strings.Repeat("p", maxLoanedToLen+1)}, "loaned_to"},
		{"loan_due_at too long", db.ItemInput{LoanDueAt: strings.Repeat("d", maxItemShortFieldLen+1)}, "loan_due_at"},
		{"too many label_ids", db.ItemInput{LabelIDs: tooManyLabels}, "label_ids"},
		{"invalid location_id", db.ItemInput{LocationID: "../loc"}, "location_id"},
		{"invalid scan_candidate_id", db.ItemInput{ScanCandidateID: "bad/id"}, "scan_candidate_id"},
		{"invalid label_id element", db.ItemInput{LabelIDs: []string{"ok", "bad id"}}, "label_id"},
		{"cover URL too long", db.ItemInput{CoverSourceURL: "https://example.com/" + strings.Repeat("a", maxItemURLLen)}, "cover_source_url"},
		{"cover URL missing host", db.ItemInput{CoverSourceURL: "https:///path"}, "cover_source_url"},
		{"cover URL bad scheme", db.ItemInput{CoverSourceURL: "javascript:alert(1)"}, "cover_source_url"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateItemInputBounds(&tc.in)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestIfNoneMatchMatchesEdgeCases(t *testing.T) {
	cases := []struct {
		header string
		etag   string
		want   bool
	}{
		{"", `"abc"`, false},
		{`"abc"`, "", false},
		{"*", `"abc"`, true},
		{`"abc"`, `"abc"`, true},
		{`W/"abc"`, `"abc"`, true},
		{`w/"abc"`, `"abc"`, true},
		{`"other", "a,b\"c", W/"abc"`, `"abc"`, true},
		{`"other", "def"`, `"abc"`, false},
	}
	for _, tc := range cases {
		if got := ifNoneMatchMatches(tc.header, tc.etag); got != tc.want {
			t.Errorf("ifNoneMatchMatches(%q, %q) = %v, want %v", tc.header, tc.etag, got, tc.want)
		}
	}
}

func TestSanitizeAndResizeCoverFormats(t *testing.T) {
	for _, tc := range []struct {
		format   string
		mime     string
		wantExt  string
		w, h     int
		wantMaxW int
		wantMaxH int
	}{
		{"jpeg", "image/jpeg", ".jpg", 960, 480, maxCoverWidth, maxCoverHeight},
		{"png", "image/png", ".png", 200, 1440, maxCoverWidth, maxCoverHeight},
		{"gif", "image/gif", ".gif", 64, 64, 64, 64},
	} {
		t.Run(tc.format, func(t *testing.T) {
			raw := encodeImage(t, tc.w, tc.h, tc.format)
			out, ext, mime, err := sanitizeAndResizeCover(raw, tc.mime)
			if err != nil {
				t.Fatalf("sanitizeAndResizeCover: %v", err)
			}
			if ext != tc.wantExt || mime != tc.mime {
				t.Fatalf("got (%q, %q), want (%q, %q)", ext, mime, tc.wantExt, tc.mime)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}
			if cfg.Width > tc.wantMaxW || cfg.Height > tc.wantMaxH {
				t.Fatalf("resized dims %dx%d exceed %dx%d", cfg.Width, cfg.Height, tc.wantMaxW, tc.wantMaxH)
			}
		})
	}

	if _, _, _, err := sanitizeAndResizeCover([]byte("not-an-image"), "image/png"); err == nil {
		t.Fatal("expected error for invalid image data")
	}
	if _, _, _, err := sanitizeAndResizeCover(encodeImage(t, 16, 16, "png"), "image/webp"); err == nil {
		t.Fatal("expected error for unsupported mime type")
	}
}

func TestHandleListItemsPaginationAndFilters(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()

	loc, err := store.CreateLocation(ctx, "Living Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := store.CreateLabel(ctx, "Favorites", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	i1, err := store.CreateItem(ctx, db.ItemInput{
		Title: "Alpha", SeriesName: "Saga", VolumeNumber: "1",
		ItemType: "comic", ReadingStatus: "read", LocationID: loc.ID, LabelIDs: []string{lbl.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	_, err = store.LoanItem(ctx, i1.ID, "Alice", "2027-01-01")
	if err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if err := store.SetItemCover(ctx, i1.ID, "alpha.png", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}

	_, err = store.CreateItem(ctx, db.ItemInput{
		Title: "Beta", SeriesName: "Saga", VolumeNumber: "2",
		ItemType: "book", ReadingStatus: "unread",
	})
	if err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}
	_, err = store.CreateItem(ctx, db.ItemInput{
		Title: "Gamma", ItemType: "book", ReadingStatus: "reading",
	})
	if err != nil {
		t.Fatalf("CreateItem 3: %v", err)
	}

	// Oversized filter params return 400.
	for _, qp := range []string{
		"location_id=" + strings.Repeat("x", maxResourceIDLen+1),
		"label_id=" + strings.Repeat("x", maxResourceIDLen+1),
		"series_id=" + strings.Repeat("x", maxResourceIDLen+1),
		"item_type=" + strings.Repeat("x", maxFilterParamLen+1),
		"reading_status=" + strings.Repeat("x", maxFilterParamLen+1),
		"cover_status=" + strings.Repeat("x", maxFilterParamLen+1),
		"sort=" + strings.Repeat("x", maxFilterParamLen+1),
	} {
		rec := httptest.NewRecorder()
		srv.handleListItems(rec, httptest.NewRequest(http.MethodGet, "/api/items?"+qp, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400", qp[:20], rec.Code)
		}
	}

	decodeList := func(target string) ([]db.Item, int) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListItems(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", target, rec.Code, rec.Body.String())
		}
		var out struct {
			Items []db.Item `json:"items"`
			Total int       `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", target, err)
		}
		return out.Items, out.Total
	}

	// Pagination limit=2&offset=0 and offset=2
	page1, total1 := decodeList("/api/items?limit=2&offset=0&sort=title_asc")
	page2, total2 := decodeList("/api/items?limit=2&offset=2&sort=title_asc")
	if total1 != 3 || total2 != 3 || len(page1) != 2 || len(page2) != 1 {
		t.Fatalf("pagination mismatch: p1=%d/%d p2=%d/%d", len(page1), total1, len(page2), total2)
	}
	if page1[0].Title != "Alpha" || page1[1].Title != "Beta" || page2[0].Title != "Gamma" {
		t.Fatalf("unexpected page order: %q, %q, %q", page1[0].Title, page1[1].Title, page2[0].Title)
	}

	// Filters: loaned=true/1/false/0, location_id, label_id, series_id, cover_status
	if items, total := decodeList("/api/items?loaned=true"); total != 1 || items[0].ID != i1.ID {
		t.Fatalf("loaned=true got total=%d items=%v", total, items)
	}
	if _, total := decodeList("/api/items?loaned=1"); total != 1 {
		t.Fatalf("loaned=1 got total=%d, want 1", total)
	}
	if _, total := decodeList("/api/items?loaned=false"); total != 2 {
		t.Fatalf("loaned=false got total=%d, want 2", total)
	}
	if _, total := decodeList("/api/items?loaned=0"); total != 2 {
		t.Fatalf("loaned=0 got total=%d, want 2", total)
	}
	if _, total := decodeList("/api/items?location_id=" + loc.ID + "&label_id=" + lbl.ID); total != 1 {
		t.Fatalf("location+label filter got total=%d, want 1", total)
	}
	if _, total := decodeList("/api/items?series_id=" + i1.SeriesID); total != 2 {
		t.Fatalf("series_id filter got total=%d, want 2", total)
	}
	if _, total := decodeList("/api/items?cover_status=with_cover&limit=-5&offset=-2"); total != 1 {
		t.Fatalf("cover_status=with_cover got total=%d, want 1", total)
	}
	if _, total := decodeList("/api/items?cover_status=missing_cover"); total != 2 {
		t.Fatalf("cover_status=missing_cover got total=%d, want 2", total)
	}
}

func TestHandleCreateUpdateDeleteItemAndManualEnrich(t *testing.T) {
	store := openTestAPIStore(t)
	blobs := newNonStreamBlobStore()
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, blobs)

	// Invalid JSON and trailing JSON
	for _, body := range []string{`{bad`, `{"title":"A"}{"title":"B"}`} {
		rec := httptest.NewRecorder()
		srv.handleCreateItem(rec, httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create body %q = %d, want 400", body, rec.Code)
		}
	}

	// Both summary and cover_source_url sets enrich_status="manual"
	rec := httptest.NewRecorder()
	srv.handleCreateItem(rec, httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(
		`{"title":"Manual Book","summary":"A summary","cover_source_url":"https://example.com/cover.jpg"}`,
	)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create manual status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created db.Item
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.EnrichStatus != "manual" {
		t.Fatalf("EnrichStatus = %q, want manual", created.EnrichStatus)
	}

	// Update invalid ID / invalid JSON / bounds
	for _, tc := range []struct {
		id, body string
	}{
		{"../bad", `{"title":"X"}`},
		{created.ID, `{bad`},
		{created.ID, `{"title":"` + strings.Repeat("z", maxItemTitleLen+1) + `"}`},
	} {
		ureq := httptest.NewRequest(http.MethodPut, "/api/items/"+tc.id, strings.NewReader(tc.body))
		ureq.SetPathValue("id", tc.id)
		urec := httptest.NewRecorder()
		srv.handleUpdateItem(urec, ureq)
		if urec.Code != http.StatusBadRequest {
			t.Fatalf("update (%q) = %d, want 400", tc.id, urec.Code)
		}
	}

	// Delete removes non-shared cover blob.
	_ = blobs.Put(context.Background(), blob.KindCovers, created.ID+".png", []byte("img"), "image/png")
	_ = store.SetItemCover(context.Background(), created.ID, created.ID+".png", "")
	dreq := httptest.NewRequest(http.MethodDelete, "/api/items/"+created.ID, nil)
	dreq.SetPathValue("id", created.ID)
	drec := httptest.NewRecorder()
	srv.handleDeleteItem(drec, dreq)
	if drec.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", drec.Code, drec.Body.String())
	}
	if blobs.Exists(context.Background(), blob.KindCovers, created.ID+".png") {
		t.Fatal("expected non-shared cover blob to be deleted")
	}

	// Delete invalid ID -> 400
	badDel := httptest.NewRequest(http.MethodDelete, "/api/items/bad", nil)
	badDel.SetPathValue("id", "..")
	badDelRec := httptest.NewRecorder()
	srv.handleDeleteItem(badDelRec, badDel)
	if badDelRec.Code != http.StatusBadRequest {
		t.Fatalf("bad delete status = %d, want 400", badDelRec.Code)
	}

	// Delete with shared cover preserves shared blob.
	item2, _ := store.CreateItem(context.Background(), db.ItemInput{Title: "Shared Cover Book"})
	sharedName := "abcdef0123456789.png"
	_ = blobs.Put(context.Background(), blob.KindSharedCovers, sharedName, []byte("shared"), "image/png")
	_ = store.SetItemCover(context.Background(), item2.ID, "shared:"+sharedName, "")
	dreq2 := httptest.NewRequest(http.MethodDelete, "/api/items/"+item2.ID, nil)
	dreq2.SetPathValue("id", item2.ID)
	drec2 := httptest.NewRecorder()
	srv.handleDeleteItem(drec2, dreq2)
	if drec2.Code != http.StatusOK {
		t.Fatalf("delete shared item = %d", drec2.Code)
	}
	if !blobs.Exists(context.Background(), blob.KindSharedCovers, sharedName) {
		t.Fatal("expected shared cover blob to be preserved on item delete")
	}
}

func TestHandleItemCoverGetUploadDeleteAndFallbackStore(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)
	nsBlobs := newNonStreamBlobStore()
	srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, store, nil, nil, nil, nsBlobs)

	item, err := store.CreateItem(ctx, db.ItemInput{Title: "Cover Item"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Invalid IDs return 400 across cover handlers.
	for _, fn := range []func(http.ResponseWriter, *http.Request){
		srv.handleGetItemCover, srv.handleUploadItemCover, srv.handleDeleteItemCover,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/items/bad/cover", nil)
		req.SetPathValue("id", "../bad")
		rec := httptest.NewRecorder()
		fn(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid id cover handler = %d, want 400", rec.Code)
		}
	}

	// No cover returns 404.
	req := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover", nil)
	req.SetPathValue("id", item.ID)
	rec := httptest.NewRecorder()
	srv.handleGetItemCover(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing cover status = %d, want 404", rec.Code)
	}

	// Upload validation errors: missing field, empty, unsupported mime, corrupt png, oversized dims.
	srvNoBlob := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	srvNoBlob.Blobs = nil
	recNB := httptest.NewRecorder()
	srvNoBlob.handleUploadItemCover(recNB, newCoverUploadRequest(t, item.ID, "cover", "a.png", encodeImage(t, 4, 4, "png")))
	if recNB.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil blob store upload = %d, want 503", recNB.Code)
	}

	for _, tc := range []struct {
		name  string
		field string
		file  string
		data  []byte
	}{
		{"missing form file", "wrong", "a.png", []byte("x")},
		{"empty file", "cover", "a.png", nil},
		{"unsupported mime", "cover", "a.txt", []byte("hello plain text")},
		{"corrupt png", "cover", "a.png", []byte("\x89PNG\r\n\x1a\nnotvalid")},
	} {
		t.Run("upload "+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.handleUploadItemCover(rec, newCoverUploadRequest(t, item.ID, tc.field, tc.file, tc.data))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	// Valid JPEG upload, then GET via non-streaming fallback store + 304 ETag.
	jpgBytes := encodeImage(t, 32, 32, "jpeg")
	recUp := httptest.NewRecorder()
	srv.handleUploadItemCover(recUp, newCoverUploadRequest(t, item.ID, "cover", "cover.jpg", jpgBytes))
	if recUp.Code != http.StatusOK {
		t.Fatalf("jpeg upload status = %d body=%s", recUp.Code, recUp.Body.String())
	}

	greq := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover", nil)
	greq.SetPathValue("id", item.ID)
	grec := httptest.NewRecorder()
	srv.handleGetItemCover(grec, greq)
	if grec.Code != http.StatusOK || grec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("get cover status=%d ct=%q", grec.Code, grec.Header().Get("Content-Type"))
	}
	sum := sha256.Sum256(grec.Body.Bytes())
	wantETag := `"` + hex.EncodeToString(sum[:]) + `"`
	if grec.Header().Get("ETag") != wantETag {
		t.Fatalf("etag = %q, want %q", grec.Header().Get("ETag"), wantETag)
	}

	greq304 := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover", nil)
	greq304.SetPathValue("id", item.ID)
	greq304.Header.Set("If-None-Match", "W/"+wantETag)
	grec304 := httptest.NewRecorder()
	srv.handleGetItemCover(grec304, greq304)
	if grec304.Code != http.StatusNotModified {
		t.Fatalf("get cover 304 status = %d, want 304", grec304.Code)
	}

	// Shared cover via non-streaming fallback store with versioned immutable cache header.
	hash := "0123456789abcdef0123456789abcdef"
	sharedName := hash + ".png"
	pngBytes := encodeImage(t, 8, 8, "png")
	_ = nsBlobs.Put(ctx, blob.KindSharedCovers, sharedName, pngBytes, "image/png")
	_ = store.SetItemCover(ctx, item.ID, "shared:"+sharedName, "")

	sreq := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover?v="+hash[:10], nil)
	sreq.SetPathValue("id", item.ID)
	srec := httptest.NewRecorder()
	srv.handleGetItemCover(srec, sreq)
	if srec.Code != http.StatusOK || !strings.Contains(srec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("shared cover status=%d cc=%q", srec.Code, srec.Header().Get("Cache-Control"))
	}

	// Delete item cover clears cover_path but preserves shared blob.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/items/"+item.ID+"/cover", nil)
	delReq.SetPathValue("id", item.ID)
	delRec := httptest.NewRecorder()
	srv.handleDeleteItemCover(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete cover status = %d body=%s", delRec.Code, delRec.Body.String())
	}
	updated, _ := store.GetItem(ctx, item.ID)
	if updated.CoverPath != "" {
		t.Fatalf("expected cleared CoverPath, got %q", updated.CoverPath)
	}
	if !nsBlobs.Exists(ctx, blob.KindSharedCovers, sharedName) {
		t.Fatal("expected shared cover blob to remain intact")
	}

	// Delete non-shared cover removes blob.
	localName := item.ID + ".png"
	_ = nsBlobs.Put(ctx, blob.KindCovers, localName, pngBytes, "image/png")
	_ = store.SetItemCover(ctx, item.ID, localName, "")
	delReq2 := httptest.NewRequest(http.MethodDelete, "/api/items/"+item.ID+"/cover", nil)
	delReq2.SetPathValue("id", item.ID)
	delRec2 := httptest.NewRecorder()
	srv.handleDeleteItemCover(delRec2, delReq2)
	if delRec2.Code != http.StatusOK || nsBlobs.Exists(ctx, blob.KindCovers, localName) {
		t.Fatalf("expected local cover deleted, status=%d exists=%v", delRec2.Code, nsBlobs.Exists(ctx, blob.KindCovers, localName))
	}

	// Missing item on delete cover -> 404
	delMissing := httptest.NewRequest(http.MethodDelete, "/api/items/missing-id/cover", nil)
	delMissing.SetPathValue("id", "missing-id")
	delMissingRec := httptest.NewRecorder()
	srv.handleDeleteItemCover(delMissingRec, delMissing)
	if delMissingRec.Code != http.StatusNotFound {
		t.Fatalf("delete missing cover = %d, want 404", delMissingRec.Code)
	}
}

func TestHandleEnrichLoanReturnAndSeriesHandlers(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	item, err := store.CreateItem(ctx, db.ItemInput{
		Title: "Dune", SeriesName: "Dune Chronicles", VolumeNumber: "1", ItemType: "book", Publisher: "Chilton",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Enrich handler: invalid ID -> 400, nil Enrich -> 503.
	ereqBad := httptest.NewRequest(http.MethodPost, "/api/items/bad/enrich", nil)
	ereqBad.SetPathValue("id", "..")
	erecBad := httptest.NewRecorder()
	srv.handleEnrichItem(erecBad, ereqBad)
	if erecBad.Code != http.StatusBadRequest {
		t.Fatalf("enrich bad id = %d, want 400", erecBad.Code)
	}
	ereqNil := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", nil)
	ereqNil.SetPathValue("id", item.ID)
	erecNil := httptest.NewRecorder()
	srv.handleEnrichItem(erecNil, ereqNil)
	if erecNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("enrich nil service = %d, want 503", erecNil.Code)
	}

	// Enrich with cover_source_url download failure returns 400 without leaking raw error.
	srv.Enrich = enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, nil)
	ereqDL := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"http://127.0.0.1:1/unreachable.jpg"}`))
	ereqDL.SetPathValue("id", item.ID)
	erecDL := httptest.NewRecorder()
	srv.handleEnrichItem(erecDL, ereqDL)
	if erecDL.Code != http.StatusBadRequest {
		t.Fatalf("enrich download fail = %d body=%s, want 400", erecDL.Code, erecDL.Body.String())
	}

	// Loan and Return bounds & invalid IDs
	for _, tc := range []struct {
		name, id, body string
	}{
		{"invalid id", "../x", `{"loaned_to":"A"}`},
		{"bad json", item.ID, `{bad`},
		{"loaned_to too long", item.ID, `{"loaned_to":"` + strings.Repeat("a", maxLoanedToLen+1) + `"}`},
		{"loan_due_at too long", item.ID, `{"loaned_to":"A","loan_due_at":"` + strings.Repeat("1", maxItemShortFieldLen+1) + `"}`},
	} {
		lreq := httptest.NewRequest(http.MethodPost, "/api/items/"+tc.id+"/loan", strings.NewReader(tc.body))
		lreq.SetPathValue("id", tc.id)
		lrec := httptest.NewRecorder()
		srv.handleLoanItem(lrec, lreq)
		if lrec.Code != http.StatusBadRequest {
			t.Fatalf("loan %s status = %d, want 400", tc.name, lrec.Code)
		}
	}
	rreqBad := httptest.NewRequest(http.MethodPost, "/api/items/bad/return", nil)
	rreqBad.SetPathValue("id", "..")
	rrecBad := httptest.NewRecorder()
	srv.handleReturnItem(rrecBad, rreqBad)
	if rrecBad.Code != http.StatusBadRequest {
		t.Fatalf("return bad id = %d, want 400", rrecBad.Code)
	}

	// Series handlers: list, get, update, wishlist-missing
	lsRec := httptest.NewRecorder()
	srv.handleListSeries(lsRec, httptest.NewRequest(http.MethodGet, "/api/series", nil))
	if lsRec.Code != http.StatusOK || !strings.Contains(lsRec.Body.String(), "Dune Chronicles") {
		t.Fatalf("list series = %d body=%s", lsRec.Code, lsRec.Body.String())
	}

	for _, id := range []string{"..", "missing-series"} {
		want := http.StatusNotFound
		if id == ".." {
			want = http.StatusBadRequest
		}
		greq := httptest.NewRequest(http.MethodGet, "/api/series/"+id, nil)
		greq.SetPathValue("id", id)
		grec := httptest.NewRecorder()
		srv.handleGetSeries(grec, greq)
		if grec.Code != want {
			t.Fatalf("get series %q = %d, want %d", id, grec.Code, want)
		}
	}

	gsReq := httptest.NewRequest(http.MethodGet, "/api/series/"+item.SeriesID, nil)
	gsReq.SetPathValue("id", item.SeriesID)
	gsRec := httptest.NewRecorder()
	srv.handleGetSeries(gsRec, gsReq)
	if gsRec.Code != http.StatusOK || !strings.Contains(gsRec.Body.String(), `"Dune Chronicles"`) {
		t.Fatalf("get series = %d body=%s", gsRec.Code, gsRec.Body.String())
	}

	// Update series validation + happy path
	for _, body := range []string{
		`{bad`,
		`{"item_type":"` + strings.Repeat("a", maxItemShortFieldLen+1) + `"}`,
		`{"publisher":"` + strings.Repeat("a", 301) + `"}`,
		`{"notes":"` + strings.Repeat("a", maxItemLongTextLen+1) + `"}`,
		`{"expected_total":-1}`,
		`{"expected_total":999999}`,
	} {
		ureq := httptest.NewRequest(http.MethodPut, "/api/series/"+item.SeriesID, strings.NewReader(body))
		ureq.SetPathValue("id", item.SeriesID)
		urec := httptest.NewRecorder()
		srv.handleUpdateSeries(urec, ureq)
		if urec.Code != http.StatusBadRequest {
			t.Fatalf("update series %q = %d, want 400", body[:min(len(body), 25)], urec.Code)
		}
	}
	usReq := httptest.NewRequest(http.MethodPut, "/api/series/"+item.SeriesID, strings.NewReader(`{"item_type":"book","publisher":"Ace","expected_total":6,"notes":"Classic"}`))
	usReq.SetPathValue("id", item.SeriesID)
	usRec := httptest.NewRecorder()
	srv.handleUpdateSeries(usRec, usReq)
	if usRec.Code != http.StatusOK || !strings.Contains(usRec.Body.String(), `"Ace"`) {
		t.Fatalf("update series valid = %d body=%s", usRec.Code, usRec.Body.String())
	}

	// Wishlist missing: invalid id, missing series, invalid volume, long title, happy path default & custom title
	for _, tc := range []struct {
		id, body string
		want     int
	}{
		{"..", `{"volume":2}`, http.StatusBadRequest},
		{"no-such-series", `{"volume":2}`, http.StatusNotFound},
		{item.SeriesID, `{"volume":0}`, http.StatusBadRequest},
		{item.SeriesID, `{"volume":2,"title":"` + strings.Repeat("t", maxItemTitleLen+1) + `"}`, http.StatusBadRequest},
	} {
		wreq := httptest.NewRequest(http.MethodPost, "/api/series/"+tc.id+"/wishlist-missing", strings.NewReader(tc.body))
		wreq.SetPathValue("id", tc.id)
		wrec := httptest.NewRecorder()
		srv.handleWishlistMissing(wrec, wreq)
		if wrec.Code != tc.want {
			t.Fatalf("wishlist (%q, %s) = %d, want %d", tc.id, tc.body[:min(len(tc.body), 20)], wrec.Code, tc.want)
		}
	}
	srv.Enrich = nil
	wlReq := httptest.NewRequest(http.MethodPost, "/api/series/"+item.SeriesID+"/wishlist-missing", strings.NewReader(`{"volume":2}`))
	wlReq.SetPathValue("id", item.SeriesID)
	wlRec := httptest.NewRecorder()
	srv.handleWishlistMissing(wlRec, wlReq)
	if wlRec.Code != http.StatusCreated {
		t.Fatalf("wishlist default title = %d body=%s", wlRec.Code, wlRec.Body.String())
	}
	var wlItem db.Item
	if err := json.Unmarshal(wlRec.Body.Bytes(), &wlItem); err != nil {
		t.Fatalf("decode wishlist item: %v", err)
	}
	if wlItem.Title != "Dune Chronicles #2" || wlItem.ReadingStatus != "wishlist" || wlItem.VolumeNumber != "2" {
		t.Fatalf("unexpected wishlist item: %+v", wlItem)
	}
}
