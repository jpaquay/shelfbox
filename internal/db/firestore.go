package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"golang.org/x/sync/singleflight"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	userCacheTTL               = 60 * time.Second
	defaultMaxUserCacheEntries = 128
	defaultMaxCachedItemsTotal = 25000
)

type fsUserSnapshot struct {
	items        []fsItemDoc
	locations    []fsLocationDoc
	labels       []fsLabelDoc
	series       []fsSeriesDoc
	pendingScans int
	fetchedAt    time.Time
}

// FirestoreStore implements Store on top of Google Cloud Firestore with per-user
// tenant isolation under users/{uid}/.
type FirestoreStore struct {
	client *firestore.Client

	cacheMu         sync.RWMutex
	cache           map[string]*fsUserSnapshot
	cacheGen        map[string]uint64
	maxCacheEntries int
	sfGroup         singleflight.Group
	seriesSf        singleflight.Group

	// Optional test hook for deterministic unit testing of snapshot singleflight & epoch invalidation.
	snapshotLoader   func(ctx context.Context, uid string) (*fsUserSnapshot, error)
	bulkImportWriter func(ctx context.Context, uid string, doc fsItemDoc) error
}

// OpenFirestore connects to a Cloud Firestore database (Standard or Enterprise edition).
func OpenFirestore(ctx context.Context, projectID, databaseID string) (*FirestoreStore, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, fmt.Errorf("%w: FIRESTORE_PROJECT_ID is required", ErrInvalid)
	}
	databaseID = strings.TrimSpace(databaseID)
	if databaseID == "" {
		databaseID = "(default)"
	}
	client, err := firestore.NewClientWithDatabase(ctx, projectID, databaseID)
	if err != nil {
		return nil, fmt.Errorf("open firestore: %w", err)
	}
	return &FirestoreStore{
		client: client,
		cache:  make(map[string]*fsUserSnapshot),
	}, nil
}

// Backend identifies the active storage driver.
func (s *FirestoreStore) Backend() string {
	return "firestore"
}

// Close closes the underlying Firestore client.
func (s *FirestoreStore) Close() error {
	if s == nil || s.client == nil {
		return nil
	}
	return s.client.Close()
}

// Ping verifies Firestore connectivity without requiring an authenticated user.
func (s *FirestoreStore) Ping(ctx context.Context) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("%w: firestore store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := s.client.Collection("_health").Doc("ping").Get(ctx)
	if err != nil && status.Code(err) != codes.NotFound {
		return err
	}
	return nil
}

// BackupTo is unsupported on Firestore because Firestore manages persistence and snapshots natively.
func (s *FirestoreStore) BackupTo(_ context.Context, _ string) error {
	return fmt.Errorf("%w: SQLite backup is only available on the sqlite storage backend", ErrUnsupported)
}

func isValidTenantUID(uid string) bool {
	if len(uid) == 0 || len(uid) > 128 || !utf8.ValidString(uid) || uid == "." || uid == ".." || strings.Contains(uid, "..") {
		return false
	}
	if strings.ContainsAny(uid, `/\?#@%`) {
		return false
	}
	for _, r := range uid {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func (s *FirestoreStore) userDoc(ctx context.Context) (*firestore.DocumentRef, error) {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return nil, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return nil, ErrInvalid
	}
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("%w: firestore store not initialized", ErrInvalid)
	}
	return s.client.Collection("users").Doc(uid), nil
}

func (s *FirestoreStore) col(ctx context.Context, name string) (*firestore.CollectionRef, error) {
	u, err := s.userDoc(ctx)
	if err != nil {
		return nil, err
	}
	return u.Collection(name), nil
}

func validateTenantAndDocKey(ctx context.Context, key, label string) error {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return ErrInvalid
	}
	if !isValidFirestoreDocKey(key) {
		return fmt.Errorf("%w: invalid %s", ErrInvalid, label)
	}
	return nil
}

type fsLocationDoc struct {
	ID          string `firestore:"id"`
	Name        string `firestore:"name"`
	Description string `firestore:"description"`
	ParentID    string `firestore:"parent_id"`
	CreatedAt   string `firestore:"created_at"`
	UpdatedAt   string `firestore:"updated_at"`
}

type fsLabelDoc struct {
	ID        string `firestore:"id"`
	Name      string `firestore:"name"`
	NameLower string `firestore:"name_lower"`
	Color     string `firestore:"color"`
	CreatedAt string `firestore:"created_at"`
}

type fsSeriesDoc struct {
	ID            string `firestore:"id"`
	Name          string `firestore:"name"`
	NameLower     string `firestore:"name_lower"`
	ItemType      string `firestore:"item_type"`
	Publisher     string `firestore:"publisher"`
	ExpectedTotal *int   `firestore:"expected_total"`
	Notes         string `firestore:"notes"`
	CreatedAt     string `firestore:"created_at"`
	UpdatedAt     string `firestore:"updated_at"`
}

type fsItemDoc struct {
	ID              string   `firestore:"id"`
	Title           string   `firestore:"title"`
	Subtitle        string   `firestore:"subtitle"`
	ItemType        string   `firestore:"item_type"`
	SeriesID        string   `firestore:"series_id"`
	SeriesName      string   `firestore:"series_name"`
	VolumeNumber    string   `firestore:"volume_number"`
	VolumeNumSort   *float64 `firestore:"volume_num_sort"`
	Authors         string   `firestore:"authors"`
	Illustrators    string   `firestore:"illustrators"`
	Publisher       string   `firestore:"publisher"`
	PublishedYear   *int     `firestore:"published_year"`
	ISBN10          string   `firestore:"isbn10"`
	ISBN13          string   `firestore:"isbn13"`
	Language        string   `firestore:"language"`
	PageCount       *int     `firestore:"page_count"`
	Summary         string   `firestore:"summary"`
	Notes           string   `firestore:"notes"`
	LocationID      string   `firestore:"location_id"`
	ReadingStatus   string   `firestore:"reading_status"`
	Rating          int      `firestore:"rating"`
	LoanedTo        string   `firestore:"loaned_to"`
	LoanedAt        string   `firestore:"loaned_at"`
	LoanDueAt       string   `firestore:"loan_due_at"`
	CoverPath       string   `firestore:"cover_path"`
	CoverSourceURL  string   `firestore:"cover_source_url"`
	EnrichStatus    string   `firestore:"enrich_status"`
	EnrichError     string   `firestore:"enrich_error"`
	ScanCandidateID string   `firestore:"scan_candidate_id"`
	LabelIDs        []string `firestore:"label_ids"`
	CreatedAt       string   `firestore:"created_at"`
	UpdatedAt       string   `firestore:"updated_at"`
}

type fsScanSessionDoc struct {
	ID                string `firestore:"id"`
	ImagePath         string `firestore:"image_path"`
	ImageMime         string `firestore:"image_mime"`
	ImageWidth        int    `firestore:"image_width"`
	ImageHeight       int    `firestore:"image_height"`
	DefaultLocationID string `firestore:"default_location_id"`
	Status            string `firestore:"status"`
	ErrorMessage      string `firestore:"error_message"`
	ModelUsed         string `firestore:"model_used"`
	TriageJSON        string `firestore:"triage_json"`
	ProgressJSON      string `firestore:"progress_json,omitempty"`
	TotalCandidates   int    `firestore:"total_candidates"`
	PendingCount      int    `firestore:"pending_count"`
	ConfirmedCount    int    `firestore:"confirmed_count"`
	SkippedCount      int    `firestore:"skipped_count"`
	CreatedAt         string `firestore:"created_at"`
	UpdatedAt         string `firestore:"updated_at"`
}

type fsScanCandidateDoc struct {
	ID              string `firestore:"id"`
	SessionID       string `firestore:"session_id"`
	Position        int    `firestore:"position"`
	BoxYMin         int    `firestore:"box_ymin"`
	BoxXMin         int    `firestore:"box_xmin"`
	BoxYMax         int    `firestore:"box_ymax"`
	BoxXMax         int    `firestore:"box_xmax"`
	RawSpineText    string `firestore:"raw_spine_text"`
	Title           string `firestore:"title"`
	Subtitle        string `firestore:"subtitle"`
	SeriesName      string `firestore:"series_name"`
	VolumeNumber    string `firestore:"volume_number"`
	Authors         string `firestore:"authors"`
	Illustrators    string `firestore:"illustrators"`
	Publisher       string `firestore:"publisher"`
	ItemType        string `firestore:"item_type"`
	Language        string `firestore:"language"`
	ISBN            string `firestore:"isbn"`
	Confidence      string `firestore:"confidence"`
	Status          string `firestore:"status"`
	ConfirmedItemID string `firestore:"confirmed_item_id"`
	CreatedAt       string `firestore:"created_at"`
	UpdatedAt       string `firestore:"updated_at"`
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func fsDocToItem(d fsItemDoc) Item {
	it := Item{
		ID:              d.ID,
		Title:           d.Title,
		Subtitle:        d.Subtitle,
		ItemType:        d.ItemType,
		SeriesID:        d.SeriesID,
		SeriesName:      d.SeriesName,
		VolumeNumber:    d.VolumeNumber,
		VolumeNumSort:   cloneFloat64Ptr(d.VolumeNumSort),
		Authors:         d.Authors,
		Illustrators:    d.Illustrators,
		Publisher:       d.Publisher,
		PublishedYear:   cloneIntPtr(d.PublishedYear),
		ISBN10:          d.ISBN10,
		ISBN13:          d.ISBN13,
		Language:        d.Language,
		PageCount:       cloneIntPtr(d.PageCount),
		Summary:         d.Summary,
		Notes:           d.Notes,
		LocationID:      d.LocationID,
		ReadingStatus:   d.ReadingStatus,
		Rating:          d.Rating,
		LoanedTo:        d.LoanedTo,
		LoanedAt:        d.LoanedAt,
		LoanDueAt:       d.LoanDueAt,
		CoverPath:       d.CoverPath,
		CoverSourceURL:  d.CoverSourceURL,
		EnrichStatus:    d.EnrichStatus,
		EnrichError:     d.EnrichError,
		ScanCandidateID: d.ScanCandidateID,
		Labels:          []Label{},
		CreatedAt:       d.CreatedAt,
		UpdatedAt:       d.UpdatedAt,
	}
	if it.CoverPath != "" {
		it.CoverURL = CoverURLForItem(it.ID, it.CoverPath)
	}
	return it
}

func fsDocToCandidate(d fsScanCandidateDoc) ScanCandidate {
	return ScanCandidate{
		ID:              d.ID,
		SessionID:       d.SessionID,
		Position:        d.Position,
		BoxYMin:         d.BoxYMin,
		BoxXMin:         d.BoxXMin,
		BoxYMax:         d.BoxYMax,
		BoxXMax:         d.BoxXMax,
		RawSpineText:    d.RawSpineText,
		Title:           d.Title,
		Subtitle:        d.Subtitle,
		SeriesName:      d.SeriesName,
		VolumeNumber:    d.VolumeNumber,
		Authors:         d.Authors,
		Illustrators:    d.Illustrators,
		Publisher:       d.Publisher,
		ItemType:        d.ItemType,
		Language:        d.Language,
		ISBN:            d.ISBN,
		Confidence:      d.Confidence,
		Status:          d.Status,
		ConfirmedItemID: d.ConfirmedItemID,
		CreatedAt:       d.CreatedAt,
		UpdatedAt:       d.UpdatedAt,
	}
}

func (s *FirestoreStore) GetSetting(ctx context.Context, key string) (string, error) {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return "", ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return "", ErrInvalid
	}
	if !isValidFirestoreDocKey(key) {
		return "", fmt.Errorf("%w: invalid setting key", ErrInvalid)
	}
	c, err := s.col(ctx, "settings")
	if err != nil {
		return "", err
	}
	snap, err := c.Doc(key).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return "", nil
		}
		return "", err
	}
	var doc struct {
		Value string `firestore:"value"`
	}
	if err := snap.DataTo(&doc); err != nil {
		return "", err
	}
	return doc.Value, nil
}

func (s *FirestoreStore) SetSetting(ctx context.Context, key, value string) error {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return ErrInvalid
	}
	if !isValidFirestoreDocKey(key) {
		return fmt.Errorf("%w: invalid setting key", ErrInvalid)
	}
	c, err := s.col(ctx, "settings")
	if err != nil {
		return err
	}
	_, err = c.Doc(key).Set(ctx, map[string]any{
		"value":      value,
		"updated_at": nowRFC3339(),
	})
	return err
}

func (s *FirestoreStore) listAllItemDocs(ctx context.Context) ([]fsItemDoc, error) {
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}
	iter := c.Documents(ctx)
	defer iter.Stop()
	var out []fsItemDoc
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsItemDoc
		if err := snap.DataTo(&d); err != nil {
			return nil, err
		}
		if d.ID == "" {
			d.ID = snap.Ref.ID
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *FirestoreStore) invalidateUser(ctx context.Context) {
	uid := UserIDFromContext(ctx)
	if uid == "" || s == nil {
		return
	}
	s.cacheMu.Lock()
	if s.cacheGen == nil {
		s.cacheGen = make(map[string]uint64)
	}
	s.cacheGen[uid]++
	if s.cache != nil {
		delete(s.cache, uid)
	}
	s.sfGroup.Forget(uid)
	s.cacheMu.Unlock()
}

func (s *FirestoreStore) setCachedSnapshot(uid string, snap *fsUserSnapshot) {
	if s == nil || uid == "" || snap == nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.storeCachedSnapshotLocked(uid, snap)
}

func (s *FirestoreStore) storeCachedSnapshotLocked(uid string, snap *fsUserSnapshot) {
	maxEntries := s.maxCacheEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxUserCacheEntries
	}
	now := time.Now()
	if s.cache == nil {
		s.cache = make(map[string]*fsUserSnapshot)
	}
	totalCachedItems := func() int {
		n := 0
		for k, v := range s.cache {
			if k != uid && v != nil {
				n += len(v.items)
			}
		}
		return n + len(snap.items)
	}
	if _, exists := s.cache[uid]; (!exists && len(s.cache) >= maxEntries) || totalCachedItems() > defaultMaxCachedItemsTotal {
		for k, v := range s.cache {
			if k != uid && (v == nil || now.Sub(v.fetchedAt) >= userCacheTTL) {
				delete(s.cache, k)
			}
		}
		for (!exists && len(s.cache) >= maxEntries) || (len(s.cache) > 0 && totalCachedItems() > defaultMaxCachedItemsTotal) {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range s.cache {
				if k == uid {
					continue
				}
				if v == nil || first || v.fetchedAt.Before(oldestTime) {
					oldestKey = k
					if v != nil {
						oldestTime = v.fetchedAt
					} else {
						oldestTime = time.Time{}
					}
					first = false
				}
			}
			if oldestKey == "" {
				break
			}
			delete(s.cache, oldestKey)
		}
	}
	s.cache[uid] = snap
}

func (s *FirestoreStore) setCachedSnapshotIfGen(uid string, snap *fsUserSnapshot, expectedGen uint64) bool {
	if s == nil || uid == "" || snap == nil {
		return false
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	curGen := uint64(0)
	if s.cacheGen != nil {
		curGen = s.cacheGen[uid]
	}
	if curGen != expectedGen {
		return false
	}
	s.storeCachedSnapshotLocked(uid, snap)
	return true
}

func (s *FirestoreStore) loadLocations(ctx context.Context) ([]fsLocationDoc, error) {
	locsCol, err := s.col(ctx, "locations")
	if err != nil {
		return nil, err
	}
	locDocs, err := locsCol.Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	locations := make([]fsLocationDoc, 0, len(locDocs))
	for _, dSnap := range locDocs {
		var d fsLocationDoc
		if err := dSnap.DataTo(&d); err != nil {
			return nil, err
		}
		if d.ID == "" {
			d.ID = dSnap.Ref.ID
		}
		locations = append(locations, d)
	}
	return locations, nil
}

func (s *FirestoreStore) loadLabels(ctx context.Context) ([]fsLabelDoc, error) {
	lblCol, err := s.col(ctx, "labels")
	if err != nil {
		return nil, err
	}
	lblDocs, err := lblCol.Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	labels := make([]fsLabelDoc, 0, len(lblDocs))
	for _, dSnap := range lblDocs {
		var d fsLabelDoc
		if err := dSnap.DataTo(&d); err != nil {
			return nil, err
		}
		if d.ID == "" {
			d.ID = dSnap.Ref.ID
		}
		labels = append(labels, d)
	}
	return labels, nil
}

func (s *FirestoreStore) fetchSnapshotFromFirestore(ctx context.Context) (*fsUserSnapshot, error) {
	var (
		items        []fsItemDoc
		locations    []fsLocationDoc
		labels       []fsLabelDoc
		series       []fsSeriesDoc
		pendingScans int

		itemsErr  error
		locsErr   error
		labelsErr error
		seriesErr error
		scansErr  error
	)

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(5)

	go func() {
		defer wg.Done()
		items, itemsErr = s.listAllItemDocs(fetchCtx)
		if itemsErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		locations, locsErr = s.loadLocations(fetchCtx)
		if locsErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		labels, labelsErr = s.loadLabels(fetchCtx)
		if labelsErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		serCol, err := s.col(fetchCtx, "series")
		if err != nil {
			seriesErr = err
			cancel()
			return
		}
		serDocs, err := serCol.Documents(fetchCtx).GetAll()
		if err != nil {
			seriesErr = err
			cancel()
			return
		}
		series = make([]fsSeriesDoc, 0, len(serDocs))
		for _, dSnap := range serDocs {
			var d fsSeriesDoc
			if err := dSnap.DataTo(&d); err != nil {
				seriesErr = err
				cancel()
				return
			}
			if d.ID == "" {
				d.ID = dSnap.Ref.ID
			}
			series = append(series, d)
		}
	}()
	go func() {
		defer wg.Done()
		scansCol, err := s.col(fetchCtx, "scan_sessions")
		if err != nil {
			scansErr = err
			cancel()
			return
		}
		pendingDocs, err := scansCol.Where("status", "==", "reviewing").Documents(fetchCtx).GetAll()
		if err != nil {
			scansErr = err
			cancel()
			return
		}
		pendingScans = len(pendingDocs)
	}()

	wg.Wait()

	for _, err := range []error{itemsErr, locsErr, labelsErr, seriesErr, scansErr} {
		if err != nil {
			return nil, err
		}
	}

	return &fsUserSnapshot{
		items:        items,
		locations:    locations,
		labels:       labels,
		series:       series,
		pendingScans: pendingScans,
		fetchedAt:    time.Now(),
	}, nil
}

func (s *FirestoreStore) getUserSnapshot(ctx context.Context) (*fsUserSnapshot, error) {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return nil, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return nil, ErrInvalid
	}

	s.cacheMu.RLock()
	if s.cache != nil {
		if snap := s.cache[uid]; snap != nil && time.Since(snap.fetchedAt) < userCacheTTL {
			s.cacheMu.RUnlock()
			return snap, nil
		}
	}
	s.cacheMu.RUnlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if s.client == nil && s.snapshotLoader == nil {
		return nil, errors.New("firestore client is nil")
	}

	ch := s.sfGroup.DoChan(uid, func() (any, error) {
		s.cacheMu.RLock()
		if s.cache != nil {
			if snap := s.cache[uid]; snap != nil && time.Since(snap.fetchedAt) < userCacheTTL {
				s.cacheMu.RUnlock()
				return snap, nil
			}
		}
		var startGen uint64
		if s.cacheGen != nil {
			startGen = s.cacheGen[uid]
		}
		s.cacheMu.RUnlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		var (
			snap *fsUserSnapshot
			err  error
		)
		if s.snapshotLoader != nil {
			snap, err = s.snapshotLoader(fetchCtx, uid)
		} else {
			snap, err = s.fetchSnapshotFromFirestore(fetchCtx)
		}
		if err != nil {
			return nil, err
		}
		if snap == nil {
			return nil, errors.New("empty user snapshot")
		}
		if snap.fetchedAt.IsZero() {
			snap.fetchedAt = time.Now()
		}
		s.setCachedSnapshotIfGen(uid, snap, startGen)
		return snap, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*fsUserSnapshot), nil
	}
}

func (s *FirestoreStore) GetStats(ctx context.Context) (Stats, error) {
	var st Stats
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return st, err
	}
	st.TotalItems = len(snap.items)
	for _, it := range snap.items {
		if it.LoanedTo != "" {
			st.LoanedCount++
		}
		if it.ReadingStatus == "wishlist" {
			st.WishlistCount++
			continue
		}
		switch it.ItemType {
		case "book":
			st.BooksCount++
		case "comic", "manga", "graphic_novel", "magazine":
			st.ComicsCount++
		}
		if it.CoverPath == "" {
			st.MissingCovers++
		}
		if it.Summary == "" {
			st.MissingSummaries++
		}
	}
	st.SeriesCount = len(snap.series)
	st.LocationsCount = len(snap.locations)
	st.PendingScans = snap.pendingScans
	return st, nil
}

func seriesSingleflightKey(uid, lowerName, publisher string) string {
	// Length-prefix tenant UID and series name so Auth0-style '|' UIDs or embedded ':'/'\x00'
	// can never collide across tenants in seriesSf.
	return fmt.Sprintf("%d:%s\x00%d:%s\x00%s", len(uid), uid, len(lowerName), lowerName, publisher)
}

func (s *FirestoreStore) ensureSeries(ctx context.Context, seriesName, itemType, publisher string) (string, error) {
	if s == nil || s.client == nil {
		return "", errors.New("firestore client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	seriesName = strings.TrimSpace(seriesName)
	publisher = strings.TrimSpace(publisher)
	if seriesName == "" {
		return "", nil
	}
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return "", ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return "", ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	lower := strings.ToLower(seriesName)
	sfKey := seriesSingleflightKey(uid, lower, publisher)

	ch := s.seriesSf.DoChan(sfKey, func() (any, error) {
		txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		c, err := s.col(txCtx, "series")
		if err != nil {
			return "", err
		}
		var seriesID string
		var invalidated bool
		err = s.client.RunTransaction(txCtx, func(_ context.Context, tx *firestore.Transaction) error {
			// Reset on each retry attempt so a contention retry that performs no write
			// never triggers a spurious cache invalidation.
			invalidated = false
			docs, qErr := tx.Documents(c.Where("name_lower", "==", lower).Limit(1)).GetAll()
			if qErr != nil {
				return qErr
			}
			if len(docs) > 0 {
				var existing fsSeriesDoc
				if dErr := docs[0].DataTo(&existing); dErr != nil {
					return dErr
				}
				if publisher != "" && existing.Publisher == "" {
					if uErr := tx.Update(docs[0].Ref, []firestore.Update{
						{Path: "publisher", Value: publisher},
						{Path: "updated_at", Value: nowRFC3339()},
					}); uErr != nil {
						return uErr
					}
					invalidated = true
				}
				seriesID = docs[0].Ref.ID
				return nil
			}

			id := newID()
			now := nowRFC3339()
			if sErr := tx.Create(c.Doc(id), fsSeriesDoc{
				ID:        id,
				Name:      seriesName,
				NameLower: lower,
				ItemType:  normalizeItemType(itemType),
				Publisher: publisher,
				CreatedAt: now,
				UpdatedAt: now,
			}); sErr != nil {
				return sErr
			}
			seriesID = id
			invalidated = true
			return nil
		})
		if err != nil {
			return "", err
		}
		if invalidated {
			s.invalidateUser(txCtx)
		}
		return seriesID, nil
	})

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	}
}

func dedupCleanLabelIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, lid := range ids {
		lid = strings.TrimSpace(lid)
		if lid != "" && !seen[lid] {
			seen[lid] = true
			out = append(out, lid)
		}
	}
	return out
}

func (s *FirestoreStore) CreateItem(ctx context.Context, in ItemInput) (*Item, error) {
	title := truncateRunes(in.Title, maxItemTitleRunes)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}

	itemType := normalizeItemType(in.ItemType)
	readingStatus := normalizeReadingStatus(in.ReadingStatus)
	rating := in.Rating
	if rating < 0 {
		rating = 0
	} else if rating > 5 {
		rating = 5
	}

	isbn10, isbn13 := normalizeISBNPair(in.ISBN10, in.ISBN13)

	enrichStatus := strings.TrimSpace(in.EnrichStatus)
	if enrichStatus == "" {
		enrichStatus = "pending"
	}

	seriesID, err := s.ensureSeries(ctx, in.SeriesName, itemType, in.Publisher)
	if err != nil {
		return nil, err
	}

	id := newID()
	now := nowRFC3339()
	doc := fsItemDoc{
		ID:              id,
		Title:           title,
		Subtitle:        truncateRunes(in.Subtitle, maxItemTitleRunes),
		ItemType:        itemType,
		SeriesID:        seriesID,
		SeriesName:      truncateRunes(in.SeriesName, maxItemMetaRunes),
		VolumeNumber:    truncateRunes(in.VolumeNumber, 64),
		VolumeNumSort:   parseVolumeSort(in.VolumeNumber),
		Authors:         truncateRunes(in.Authors, maxItemMetaRunes),
		Illustrators:    truncateRunes(in.Illustrators, maxItemMetaRunes),
		Publisher:       truncateRunes(in.Publisher, maxItemMetaRunes),
		PublishedYear:   cloneIntPtr(in.PublishedYear),
		ISBN10:          isbn10,
		ISBN13:          isbn13,
		Language:        strings.ToLower(truncateRunes(in.Language, 16)),
		PageCount:       cloneIntPtr(in.PageCount),
		Summary:         truncateRunes(in.Summary, maxItemSummaryRunes),
		Notes:           truncateRunes(in.Notes, maxItemNotesRunes),
		LocationID:      strings.TrimSpace(in.LocationID),
		ReadingStatus:   readingStatus,
		Rating:          rating,
		LoanedTo:        truncateRunes(in.LoanedTo, maxItemMetaRunes),
		LoanedAt:        strings.TrimSpace(in.LoanedAt),
		LoanDueAt:       strings.TrimSpace(in.LoanDueAt),
		CoverSourceURL:  truncateRunes(in.CoverSourceURL, 2048),
		EnrichStatus:    enrichStatus,
		ScanCandidateID: strings.TrimSpace(in.ScanCandidateID),
		LabelIDs:        dedupCleanLabelIDs(in.LabelIDs),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if _, err := c.Doc(id).Set(ctx, doc); err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.hydrateSingleDoc(ctx, doc)
}

func (s *FirestoreStore) UpdateItem(ctx context.Context, id string, in ItemInput) (*Item, error) {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return nil, err
	}
	title := truncateRunes(in.Title, maxItemTitleRunes)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}

	itemType := normalizeItemType(in.ItemType)
	readingStatus := normalizeReadingStatus(in.ReadingStatus)
	rating := in.Rating
	if rating < 0 {
		rating = 0
	} else if rating > 5 {
		rating = 5
	}
	isbn10, isbn13 := normalizeISBNPair(in.ISBN10, in.ISBN13)

	docRef := c.Doc(id)
	// Verify item exists before ensureSeries so updating a missing item never creates an orphan series doc.
	if _, err := docRef.Get(ctx); err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}

	seriesID, err := s.ensureSeries(ctx, in.SeriesName, itemType, in.Publisher)
	if err != nil {
		return nil, err
	}

	enrichStatus := strings.TrimSpace(in.EnrichStatus)
	if enrichStatus == "" {
		enrichStatus = "manual"
	}

	var updatedDoc fsItemDoc
	err = s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var cur fsItemDoc
		if err := snap.DataTo(&cur); err != nil {
			return err
		}

		coverSourceURL := cur.CoverSourceURL
		if strings.TrimSpace(in.CoverSourceURL) != "" {
			coverSourceURL = strings.TrimSpace(in.CoverSourceURL)
		}

		labelIDs := cur.LabelIDs
		if in.LabelIDs != nil {
			labelIDs = dedupCleanLabelIDs(in.LabelIDs)
		}

		cur.Title = title
		cur.Subtitle = truncateRunes(in.Subtitle, maxItemTitleRunes)
		cur.ItemType = itemType
		cur.SeriesID = seriesID
		cur.SeriesName = truncateRunes(in.SeriesName, maxItemMetaRunes)
		cur.VolumeNumber = truncateRunes(in.VolumeNumber, 64)
		cur.VolumeNumSort = parseVolumeSort(in.VolumeNumber)
		cur.Authors = truncateRunes(in.Authors, maxItemMetaRunes)
		cur.Illustrators = truncateRunes(in.Illustrators, maxItemMetaRunes)
		cur.Publisher = truncateRunes(in.Publisher, maxItemMetaRunes)
		cur.PublishedYear = cloneIntPtr(in.PublishedYear)
		cur.ISBN10 = isbn10
		cur.ISBN13 = isbn13
		cur.Language = strings.ToLower(truncateRunes(in.Language, 16))
		cur.PageCount = cloneIntPtr(in.PageCount)
		cur.Summary = truncateRunes(in.Summary, maxItemSummaryRunes)
		cur.Notes = truncateRunes(in.Notes, maxItemNotesRunes)
		cur.LocationID = strings.TrimSpace(in.LocationID)
		cur.ReadingStatus = readingStatus
		cur.Rating = rating
		cur.LoanedTo = truncateRunes(in.LoanedTo, maxItemMetaRunes)
		cur.LoanedAt = strings.TrimSpace(in.LoanedAt)
		cur.LoanDueAt = strings.TrimSpace(in.LoanDueAt)
		cur.CoverSourceURL = truncateRunes(coverSourceURL, 2048)
		cur.EnrichStatus = enrichStatus
		cur.LabelIDs = labelIDs
		cur.UpdatedAt = nowRFC3339()
		if cur.ID == "" {
			cur.ID = id
		}
		updatedDoc = cur

		return tx.Set(docRef, cur)
	})
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.hydrateSingleDoc(ctx, updatedDoc)
}

func (s *FirestoreStore) DeleteItem(ctx context.Context, id string) error {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	ref := c.Doc(id)
	if _, err := ref.Get(ctx); err != nil {
		if status.Code(err) == codes.NotFound {
			return ErrNotFound
		}
		return err
	}
	if _, err = ref.Delete(ctx); err != nil {
		return err
	}
	s.invalidateUser(ctx)
	return nil
}

func (s *FirestoreStore) SetItemEnrichment(ctx context.Context, id, coverPath, coverSourceURL, summary, isbn10, isbn13, publisher string, year, pageCount *int, statusStr, errMsg string) error {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	yearCopy := cloneIntPtr(year)
	pageCountCopy := cloneIntPtr(pageCount)
	docRef := c.Doc(id)
	err = s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var cur fsItemDoc
		if err := snap.DataTo(&cur); err != nil {
			return err
		}
		if coverPath != "" {
			cur.CoverPath = coverPath
		}
		if coverSourceURL != "" {
			cur.CoverSourceURL = coverSourceURL
		}
		if cur.Summary == "" && summary != "" {
			cur.Summary = summary
		}
		if cur.ISBN10 == "" && isbn10 != "" {
			cur.ISBN10 = isbn10
		}
		if cur.ISBN13 == "" && isbn13 != "" {
			cur.ISBN13 = isbn13
		}
		if cur.Publisher == "" && publisher != "" {
			cur.Publisher = publisher
		}
		if cur.PublishedYear == nil && yearCopy != nil {
			cur.PublishedYear = cloneIntPtr(yearCopy)
		}
		if cur.PageCount == nil && pageCountCopy != nil {
			cur.PageCount = cloneIntPtr(pageCountCopy)
		}
		cur.EnrichStatus = statusStr
		cur.EnrichError = errMsg
		cur.UpdatedAt = nowRFC3339()

		return tx.Set(docRef, cur)
	})
	if err == nil {
		s.invalidateUser(ctx)
	}
	return err
}

func (s *FirestoreStore) SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	updates := []firestore.Update{
		{Path: "cover_path", Value: coverPath},
		{Path: "updated_at", Value: nowRFC3339()},
	}
	if sourceURL != "" {
		updates = append(updates, firestore.Update{Path: "cover_source_url", Value: sourceURL})
	}
	_, err = c.Doc(id).Update(ctx, updates)
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	if err == nil {
		s.invalidateUser(ctx)
	}
	return err
}

func (s *FirestoreStore) ClearItemCover(ctx context.Context, id string) error {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	_, err = c.Doc(id).Update(ctx, []firestore.Update{
		{Path: "cover_path", Value: ""},
		{Path: "cover_source_url", Value: ""},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	if err == nil {
		s.invalidateUser(ctx)
	}
	return err
}

func (s *FirestoreStore) LoanItem(ctx context.Context, id, loanedTo, dueAt string) (*Item, error) {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return nil, err
	}
	loanedTo = truncateRunes(loanedTo, maxItemMetaRunes)
	if loanedTo == "" {
		return nil, fmt.Errorf("%w: loaned_to is required", ErrInvalid)
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}
	now := nowRFC3339()
	_, err = c.Doc(id).Update(ctx, []firestore.Update{
		{Path: "loaned_to", Value: loanedTo},
		{Path: "loaned_at", Value: now},
		{Path: "loan_due_at", Value: strings.TrimSpace(dueAt)},
		{Path: "updated_at", Value: now},
	})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetItem(ctx, id)
}

func (s *FirestoreStore) ReturnItem(ctx context.Context, id string) (*Item, error) {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return nil, err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}
	_, err = c.Doc(id).Update(ctx, []firestore.Update{
		{Path: "loaned_to", Value: ""},
		{Path: "loaned_at", Value: ""},
		{Path: "loan_due_at", Value: ""},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetItem(ctx, id)
}

func hydrateFromSnapshot(snap *fsUserSnapshot, docs []fsItemDoc) []Item {
	if len(docs) == 0 {
		return []Item{}
	}
	locs := locationsFromSnapshot(snap)
	locPaths := make(map[string]string, len(locs))
	for _, l := range locs {
		locPaths[l.ID] = l.Path
	}
	var labelMap map[string]Label
	if snap != nil {
		labelMap = make(map[string]Label, len(snap.labels))
		for _, lb := range snap.labels {
			labelMap[lb.ID] = Label{
				ID:        lb.ID,
				Name:      lb.Name,
				Color:     lb.Color,
				CreatedAt: lb.CreatedAt,
			}
		}
	}

	items := make([]Item, 0, len(docs))
	for _, d := range docs {
		it := fsDocToItem(d)
		if it.LocationID != "" {
			it.LocationPath = locPaths[it.LocationID]
		}
		for _, lid := range d.LabelIDs {
			if lb, ok := labelMap[lid]; ok {
				it.Labels = append(it.Labels, lb)
			}
		}
		items = append(items, it)
	}
	return items
}

func (s *FirestoreStore) hydrateSingleDoc(ctx context.Context, doc fsItemDoc) (*Item, error) {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return nil, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return nil, ErrInvalid
	}

	// Fast path: use warm snapshot for location paths & labels if available.
	s.cacheMu.RLock()
	var cachedSnap *fsUserSnapshot
	if s.cache != nil {
		if snap := s.cache[uid]; snap != nil && time.Since(snap.fetchedAt) < userCacheTTL {
			cachedSnap = snap
		}
	}
	s.cacheMu.RUnlock()

	if cachedSnap != nil {
		items := hydrateFromSnapshot(cachedSnap, []fsItemDoc{doc})
		return &items[0], nil
	}

	// Avoid loading all items/series/scans just to hydrate a single item's location & labels.
	var (
		locs   []fsLocationDoc
		labels []fsLabelDoc
	)
	if doc.LocationID != "" && s.client != nil {
		var err error
		locs, err = s.loadLocations(ctx)
		if err != nil {
			return nil, err
		}
	}
	if len(doc.LabelIDs) > 0 && s.client != nil {
		var err error
		labels, err = s.loadLabels(ctx)
		if err != nil {
			return nil, err
		}
	}
	miniSnap := &fsUserSnapshot{
		locations: locs,
		labels:    labels,
	}
	items := hydrateFromSnapshot(miniSnap, []fsItemDoc{doc})
	return &items[0], nil
}

func (s *FirestoreStore) GetItem(ctx context.Context, id string) (*Item, error) {
	if err := validateTenantAndDocKey(ctx, id, "item ID"); err != nil {
		return nil, err
	}
	c, err := s.col(ctx, "items")
	if err != nil {
		return nil, err
	}
	snap, err := c.Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var doc fsItemDoc
	if err := snap.DataTo(&doc); err != nil {
		return nil, err
	}
	if doc.ID == "" {
		doc.ID = snap.Ref.ID
	}
	return s.hydrateSingleDoc(ctx, doc)
}

func (s *FirestoreStore) ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	docs := snap.items

	var allowedLocs map[string]bool
	if strings.TrimSpace(f.LocationID) != "" {
		locs := locationsFromSnapshot(snap)
		ids, ok := collectSubtreeIDs(locs, strings.TrimSpace(f.LocationID))
		if !ok {
			return []Item{}, 0, nil
		}
		allowedLocs = make(map[string]bool, len(ids))
		for _, id := range ids {
			allowedLocs[id] = true
		}
	}

	lblFilter := strings.TrimSpace(f.LabelID)
	typeFilter := strings.ToLower(strings.TrimSpace(f.ItemType))
	statusFilter := strings.ToLower(strings.TrimSpace(f.ReadingStatus))
	coverFilter := strings.ToLower(strings.TrimSpace(f.CoverStatus))
	seriesFilter := strings.TrimSpace(f.SeriesID)

	var matched []fsItemDoc
	for _, d := range docs {
		if allowedLocs != nil && !allowedLocs[d.LocationID] {
			continue
		}
		if lblFilter != "" {
			hasLbl := false
			for _, lid := range d.LabelIDs {
				if lid == lblFilter {
					hasLbl = true
					break
				}
			}
			if !hasLbl {
				continue
			}
		}
		if typeFilter != "" && strings.ToLower(d.ItemType) != typeFilter {
			continue
		}
		if statusFilter != "" && strings.ToLower(d.ReadingStatus) != statusFilter {
			continue
		}
		switch coverFilter {
		case "with_cover":
			if d.CoverPath == "" {
				continue
			}
		case "missing_cover":
			if d.CoverPath != "" {
				continue
			}
		}
		if f.Loaned != nil {
			isLoaned := d.LoanedTo != ""
			if *f.Loaned != isLoaned {
				continue
			}
		}
		if seriesFilter != "" && d.SeriesID != seriesFilter {
			continue
		}
		it := fsDocToItem(d)
		if !matchesSearchTokens(it, f.Query) {
			continue
		}
		matched = append(matched, d)
	}

	items := hydrateFromSnapshot(snap, matched)
	sortItems(items, f.Sort)

	total := len(items)
	limit := normalizeListLimit(f.Limit)
	offset := normalizeListOffset(f.Offset)
	if offset >= total {
		return []Item{}, total, nil
	}
	end := total
	if limit < total-offset {
		end = offset + limit
	}
	return items[offset:end], total, nil
}

func (s *FirestoreStore) ListItemsNeedingEnrichment(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > MaxListItemsLimit {
		limit = MaxListItemsLimit
	}
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range snap.items {
		if d.ReadingStatus != "wishlist" && d.EnrichStatus != "failed" && (d.CoverPath == "" || d.Summary == "") {
			out = append(out, d.ID)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *FirestoreStore) ListItemSignatures(ctx context.Context) ([]ItemSignature, error) {
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return nil, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return nil, ErrInvalid
	}

	// Fast path: serve from warm in-memory snapshot without any Firestore reads.
	s.cacheMu.RLock()
	var cached *fsUserSnapshot
	if s.cache != nil {
		if snap := s.cache[uid]; snap != nil && time.Since(snap.fetchedAt) < userCacheTTL {
			cached = snap
		}
	}
	s.cacheMu.RUnlock()
	if cached != nil {
		out := make([]ItemSignature, 0, len(cached.items))
		for _, d := range cached.items {
			if d.ReadingStatus == "wishlist" {
				continue
			}
			out = append(out, ItemSignature{
				Title:        d.Title,
				SeriesName:   d.SeriesName,
				VolumeNumber: d.VolumeNumber,
				Authors:      d.Authors,
				ISBN10:       d.ISBN10,
				ISBN13:       d.ISBN13,
			})
		}
		return out, nil
	}

	// On cold cache against real Firestore, project only identity fields instead of hydrating all 5 collections.
	if s.client != nil && s.snapshotLoader == nil {
		c, err := s.col(ctx, "items")
		if err != nil {
			return nil, err
		}
		snaps, err := c.Select("title", "series_name", "volume_number", "authors", "isbn10", "isbn13", "reading_status").Documents(ctx).GetAll()
		if err != nil {
			return nil, err
		}
		out := make([]ItemSignature, 0, len(snaps))
		for _, ds := range snaps {
			var d fsItemDoc
			if err := ds.DataTo(&d); err != nil {
				return nil, err
			}
			if d.ReadingStatus == "wishlist" {
				continue
			}
			out = append(out, ItemSignature{
				Title:        d.Title,
				SeriesName:   d.SeriesName,
				VolumeNumber: d.VolumeNumber,
				Authors:      d.Authors,
				ISBN10:       d.ISBN10,
				ISBN13:       d.ISBN13,
			})
		}
		return out, nil
	}

	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ItemSignature, 0, len(snap.items))
	for _, d := range snap.items {
		if d.ReadingStatus == "wishlist" {
			continue
		}
		out = append(out, ItemSignature{
			Title:        d.Title,
			SeriesName:   d.SeriesName,
			VolumeNumber: d.VolumeNumber,
			Authors:      d.Authors,
			ISBN10:       d.ISBN10,
			ISBN13:       d.ISBN13,
		})
	}
	return out, nil
}

func (s *FirestoreStore) ListSeries(ctx context.Context) ([]Series, error) {
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	bySeries := make(map[string][]Item)
	for _, d := range snap.items {
		if d.SeriesID != "" {
			bySeries[d.SeriesID] = append(bySeries[d.SeriesID], fsDocToItem(d))
		}
	}

	out := make([]Series, 0, len(snap.series))
	for _, d := range snap.series {
		sr := Series{
			ID:            d.ID,
			Name:          d.Name,
			ItemType:      d.ItemType,
			Publisher:     d.Publisher,
			ExpectedTotal: cloneIntPtr(d.ExpectedTotal),
			Notes:         d.Notes,
			CreatedAt:     d.CreatedAt,
			UpdatedAt:     d.UpdatedAt,
		}
		computeSeriesMetrics(&sr, bySeries[sr.ID], false)
		out = append(out, sr)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni := strings.ToLower(out[i].Name)
		nj := strings.ToLower(out[j].Name)
		if ni != nj {
			return ni < nj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *FirestoreStore) GetSeries(ctx context.Context, id string) (*Series, error) {
	if err := validateTenantAndDocKey(ctx, id, "series ID"); err != nil {
		return nil, err
	}
	c, err := s.col(ctx, "series")
	if err != nil {
		return nil, err
	}
	snap, err := c.Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d fsSeriesDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	if d.ID == "" {
		d.ID = snap.Ref.ID
	}
	items, _, err := s.ListItems(ctx, ItemFilter{SeriesID: d.ID, Sort: "series_asc", Limit: 2000})
	if err != nil {
		return nil, err
	}
	sr := Series{
		ID:            d.ID,
		Name:          d.Name,
		ItemType:      d.ItemType,
		Publisher:     d.Publisher,
		ExpectedTotal: d.ExpectedTotal,
		Notes:         d.Notes,
		CreatedAt:     d.CreatedAt,
		UpdatedAt:     d.UpdatedAt,
	}
	computeSeriesMetrics(&sr, items, true)
	return &sr, nil
}

func (s *FirestoreStore) UpdateSeries(ctx context.Context, id, itemType, publisher string, expectedTotal *int, notes string) (*Series, error) {
	if err := validateTenantAndDocKey(ctx, id, "series ID"); err != nil {
		return nil, err
	}
	if expectedTotal != nil && *expectedTotal < 0 {
		expectedTotal = nil
	} else {
		expectedTotal = cloneIntPtr(expectedTotal)
	}
	c, err := s.col(ctx, "series")
	if err != nil {
		return nil, err
	}
	updates := []firestore.Update{
		{Path: "publisher", Value: strings.TrimSpace(publisher)},
		{Path: "expected_total", Value: expectedTotal},
		{Path: "notes", Value: strings.TrimSpace(notes)},
		{Path: "updated_at", Value: nowRFC3339()},
	}
	if strings.TrimSpace(itemType) != "" {
		updates = append(updates, firestore.Update{Path: "item_type", Value: normalizeItemType(itemType)})
	}
	_, err = c.Doc(id).Update(ctx, updates)
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetSeries(ctx, id)
}

func locationsFromSnapshot(snap *fsUserSnapshot) []Location {
	if snap == nil {
		return []Location{}
	}
	directCounts := make(map[string]int)
	for _, it := range snap.items {
		if it.LocationID != "" {
			directCounts[it.LocationID]++
		}
	}
	locs := make([]Location, 0, len(snap.locations))
	for _, d := range snap.locations {
		locs = append(locs, Location{
			ID:          d.ID,
			Name:        d.Name,
			Description: d.Description,
			ParentID:    d.ParentID,
			DirectCount: directCounts[d.ID],
			CreatedAt:   d.CreatedAt,
			UpdatedAt:   d.UpdatedAt,
		})
	}
	return buildLocationTree(locs)
}

func (s *FirestoreStore) ListLocations(ctx context.Context) ([]Location, error) {
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return locationsFromSnapshot(snap), nil
}

func (s *FirestoreStore) GetLocation(ctx context.Context, id string) (*Location, error) {
	locs, err := s.ListLocations(ctx)
	if err != nil {
		return nil, err
	}
	for i := range locs {
		if locs[i].ID == id {
			return &locs[i], nil
		}
	}
	return nil, ErrNotFound
}

func (s *FirestoreStore) CreateLocation(ctx context.Context, name, description, parentID string) (*Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: location name is required", ErrInvalid)
	}
	c, err := s.col(ctx, "locations")
	if err != nil {
		return nil, err
	}
	parentID = strings.TrimSpace(parentID)
	if parentID != "" {
		if err := validateTenantAndDocKey(ctx, parentID, "parent location ID"); err != nil {
			return nil, err
		}
		if _, err := c.Doc(parentID).Get(ctx); err != nil {
			if status.Code(err) == codes.NotFound {
				return nil, fmt.Errorf("%w: parent location does not exist", ErrInvalid)
			}
			return nil, err
		}
	}
	id := newID()
	now := nowRFC3339()
	_, err = c.Doc(id).Set(ctx, fsLocationDoc{
		ID:          id,
		Name:        name,
		Description: strings.TrimSpace(description),
		ParentID:    parentID,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetLocation(ctx, id)
}

func validateLocationParent(locs []Location, id, parentID string) error {
	if parentID == "" {
		return nil
	}
	descendants, ok := collectSubtreeIDs(locs, id)
	if !ok {
		return ErrNotFound
	}
	for _, d := range descendants {
		if d == parentID {
			return fmt.Errorf("%w: circular parent location", ErrInvalid)
		}
	}
	for _, l := range locs {
		if l.ID == parentID {
			return nil
		}
	}
	return fmt.Errorf("%w: parent location not found", ErrInvalid)
}

func (s *FirestoreStore) UpdateLocation(ctx context.Context, id, name, description, parentID string) (*Location, error) {
	if err := validateTenantAndDocKey(ctx, id, "location ID"); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: location name is required", ErrInvalid)
	}
	parentID = strings.TrimSpace(parentID)
	if parentID != "" {
		if !isValidFirestoreDocKey(parentID) {
			return nil, fmt.Errorf("%w: invalid parent location ID", ErrInvalid)
		}
	}
	if parentID == id {
		return nil, fmt.Errorf("%w: location cannot be its own parent", ErrInvalid)
	}
	c, err := s.col(ctx, "locations")
	if err != nil {
		return nil, err
	}
	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ref := c.Doc(id)
		if _, gErr := tx.Get(ref); gErr != nil {
			if status.Code(gErr) == codes.NotFound {
				return ErrNotFound
			}
			return gErr
		}
		if parentID != "" {
			snaps, qErr := tx.Documents(c).GetAll()
			if qErr != nil {
				return qErr
			}
			locs := make([]Location, 0, len(snaps))
			for _, ds := range snaps {
				var d fsLocationDoc
				if dErr := ds.DataTo(&d); dErr != nil {
					return dErr
				}
				lid := d.ID
				if lid == "" {
					lid = ds.Ref.ID
				}
				locs = append(locs, Location{ID: lid, Name: d.Name, ParentID: d.ParentID})
			}
			if vErr := validateLocationParent(locs, id, parentID); vErr != nil {
				return vErr
			}
		}
		return tx.Update(ref, []firestore.Update{
			{Path: "name", Value: name},
			{Path: "description", Value: strings.TrimSpace(description)},
			{Path: "parent_id", Value: parentID},
			{Path: "updated_at", Value: nowRFC3339()},
		})
	})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetLocation(ctx, id)
}

func (s *FirestoreStore) DeleteLocation(ctx context.Context, id string) error {
	if err := validateTenantAndDocKey(ctx, id, "location ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "locations")
	if err != nil {
		return err
	}
	if _, err := c.Doc(id).Get(ctx); err != nil {
		if status.Code(err) == codes.NotFound {
			return ErrNotFound
		}
		return err
	}
	children, err := c.Where("parent_id", "==", id).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	itemCol, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	items, err := itemCol.Where("location_id", "==", id).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	if _, err := c.Doc(id).Delete(ctx); err != nil {
		return err
	}
	defer s.invalidateUser(ctx)

	if len(children) == 0 && len(items) == 0 {
		return nil
	}
	// Detach children and items referencing this location in bulk.
	bw := s.client.BulkWriter(ctx)
	jobs := make([]*firestore.BulkWriterJob, 0, len(children)+len(items))
	for _, ch := range children {
		job, jErr := bw.Update(ch.Ref, []firestore.Update{{Path: "parent_id", Value: ""}})
		if jErr != nil {
			bw.End()
			return jErr
		}
		jobs = append(jobs, job)
	}
	for _, it := range items {
		job, jErr := bw.Update(it.Ref, []firestore.Update{{Path: "location_id", Value: ""}})
		if jErr != nil {
			bw.End()
			return jErr
		}
		jobs = append(jobs, job)
	}
	bw.End()
	for _, job := range jobs {
		if _, jErr := job.Results(); jErr != nil {
			return jErr
		}
	}
	return nil
}

func (s *FirestoreStore) ListLabels(ctx context.Context) ([]Label, error) {
	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, it := range snap.items {
		for _, lid := range it.LabelIDs {
			counts[lid]++
		}
	}
	out := make([]Label, 0, len(snap.labels))
	for _, d := range snap.labels {
		out = append(out, Label{
			ID:        d.ID,
			Name:      d.Name,
			Color:     d.Color,
			ItemCount: counts[d.ID],
			CreatedAt: d.CreatedAt,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni := strings.ToLower(out[i].Name)
		nj := strings.ToLower(out[j].Name)
		if ni != nj {
			return ni < nj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *FirestoreStore) GetLabel(ctx context.Context, id string) (*Label, error) {
	labels, err := s.ListLabels(ctx)
	if err != nil {
		return nil, err
	}
	for i := range labels {
		if labels[i].ID == id {
			return &labels[i], nil
		}
	}
	return nil, ErrNotFound
}

func (s *FirestoreStore) CreateLabel(ctx context.Context, name, color string) (*Label, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: label name is required", ErrInvalid)
	}
	if utf8.RuneCountInString(name) > maxLabelNameRunes {
		return nil, fmt.Errorf("%w: label name exceeds maximum length", ErrInvalid)
	}
	c, err := s.col(ctx, "labels")
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(name)
	normColor := normalizeHexColor(color)
	id := newID()
	now := nowRFC3339()
	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		existing, qErr := tx.Documents(c.Where("name_lower", "==", lower).Limit(1)).GetAll()
		if qErr != nil {
			return qErr
		}
		if len(existing) > 0 {
			return fmt.Errorf("%w: label already exists", ErrConflict)
		}
		return tx.Create(c.Doc(id), fsLabelDoc{
			ID:        id,
			Name:      name,
			NameLower: lower,
			Color:     normColor,
			CreatedAt: now,
		})
	})
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return &Label{
		ID:        id,
		Name:      name,
		Color:     normColor,
		ItemCount: 0,
		CreatedAt: now,
	}, nil
}

func (s *FirestoreStore) UpdateLabel(ctx context.Context, id, name, color string) (*Label, error) {
	if err := validateTenantAndDocKey(ctx, id, "label ID"); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: label name is required", ErrInvalid)
	}
	if utf8.RuneCountInString(name) > maxLabelNameRunes {
		return nil, fmt.Errorf("%w: label name exceeds maximum length", ErrInvalid)
	}
	c, err := s.col(ctx, "labels")
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(name)
	normColor := normalizeHexColor(color)
	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ref := c.Doc(id)
		if _, gErr := tx.Get(ref); gErr != nil {
			if status.Code(gErr) == codes.NotFound {
				return ErrNotFound
			}
			return gErr
		}
		existing, qErr := tx.Documents(c.Where("name_lower", "==", lower)).GetAll()
		if qErr != nil {
			return qErr
		}
		for _, snap := range existing {
			if snap.Ref.ID != id {
				return fmt.Errorf("%w: label already exists", ErrConflict)
			}
		}
		return tx.Update(ref, []firestore.Update{
			{Path: "name", Value: name},
			{Path: "name_lower", Value: lower},
			{Path: "color", Value: normColor},
		})
	})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetLabel(ctx, id)
}

func (s *FirestoreStore) DeleteLabel(ctx context.Context, id string) error {
	if err := validateTenantAndDocKey(ctx, id, "label ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "labels")
	if err != nil {
		return err
	}
	if _, err := c.Doc(id).Get(ctx); err != nil {
		if status.Code(err) == codes.NotFound {
			return ErrNotFound
		}
		return err
	}
	itemCol, err := s.col(ctx, "items")
	if err != nil {
		return err
	}
	items, err := itemCol.Where("label_ids", "array-contains", id).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	if _, err := c.Doc(id).Delete(ctx); err != nil {
		return err
	}
	defer s.invalidateUser(ctx)

	if len(items) > 0 {
		bw := s.client.BulkWriter(ctx)
		jobs := make([]*firestore.BulkWriterJob, 0, len(items))
		for _, snap := range items {
			job, jErr := bw.Update(snap.Ref, []firestore.Update{
				{Path: "label_ids", Value: firestore.ArrayRemove(id)},
			})
			if jErr != nil {
				bw.End()
				return jErr
			}
			jobs = append(jobs, job)
		}
		bw.End()
		for _, job := range jobs {
			if _, jErr := job.Results(); jErr != nil {
				return jErr
			}
		}
	}
	return nil
}

func (s *FirestoreStore) CreateScanSession(ctx context.Context, imagePath, imageMime string, width, height int, defaultLocationID, modelUsed string) (*ScanSession, error) {
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	id := newID()
	now := nowRFC3339()
	_, err = c.Doc(id).Set(ctx, fsScanSessionDoc{
		ID:                id,
		ImagePath:         imagePath,
		ImageMime:         imageMime,
		ImageWidth:        width,
		ImageHeight:       height,
		DefaultLocationID: strings.TrimSpace(defaultLocationID),
		Status:            "analyzing",
		ModelUsed:         modelUsed,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	if err != nil {
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetScanSession(ctx, id)
}

func (s *FirestoreStore) SetScanImagePath(ctx context.Context, sessionID, imagePath string) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	_, err = c.Doc(sessionID).Update(ctx, []firestore.Update{
		{Path: "image_path", Value: imagePath},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) SetScanTriage(ctx context.Context, sessionID, triageJSON string) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(triageJSON)
	if trimmed != "" && !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("%w: invalid triage JSON", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	_, err = c.Doc(sessionID).Update(ctx, []firestore.Update{
		{Path: "triage_json", Value: trimmed},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) SetScanProgress(ctx context.Context, sessionID, progressJSON string) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(progressJSON)
	if trimmed != "" && !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("%w: invalid progress JSON", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	_, err = c.Doc(sessionID).Update(ctx, []firestore.Update{
		{Path: "progress_json", Value: trimmed},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) checkScanSessionTransition(curStatus, nextStatus string) error {
	if (curStatus == "failed" || curStatus == "completed") && nextStatus != curStatus {
		return fmt.Errorf("%w: cannot transition scan session from %s to %s", ErrConflict, curStatus, nextStatus)
	}
	return nil
}

func (s *FirestoreStore) deleteScanCandidateRefs(ctx context.Context, refs []*firestore.DocumentRef) {
	if s == nil || s.client == nil || len(refs) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	bw := s.client.BulkWriter(cleanupCtx)
	for _, ref := range refs {
		_, _ = bw.Delete(ref)
	}
	bw.End()
}

func (s *FirestoreStore) SaveScanResults(ctx context.Context, sessionID, statusStr, errMsg string, candidates []ScanCandidateInput) (*ScanSession, error) {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return nil, err
	}
	if !isValidScanSessionStatus(statusStr) {
		return nil, fmt.Errorf("%w: invalid scan session status", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	sessRef := c.Doc(sessionID)

	// Guard existence and terminal state BEFORE writing any candidate subcollection docs.
	preSnap, err := sessRef.Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var preDoc fsScanSessionDoc
	if err := preSnap.DataTo(&preDoc); err != nil {
		return nil, err
	}
	if err := s.checkScanSessionTransition(preDoc.Status, statusStr); err != nil {
		return nil, err
	}

	candCol := sessRef.Collection("candidates")
	now := nowRFC3339()

	bw := s.client.BulkWriter(ctx)
	jobs := make([]*firestore.BulkWriterJob, 0, len(candidates))
	writtenRefs := make([]*firestore.DocumentRef, 0, len(candidates))
	for idx, cand := range candidates {
		pos := cand.Position
		if pos <= 0 {
			pos = idx + 1
		}
		conf := strings.ToLower(strings.TrimSpace(cand.Confidence))
		if conf != "high" && conf != "medium" && conf != "low" {
			conf = "medium"
		}
		cid := newID()
		ref := candCol.Doc(cid)
		job, err := bw.Set(ref, fsScanCandidateDoc{
			ID:           cid,
			SessionID:    sessionID,
			Position:     pos,
			BoxYMin:      cand.BoxYMin,
			BoxXMin:      cand.BoxXMin,
			BoxYMax:      cand.BoxYMax,
			BoxXMax:      cand.BoxXMax,
			RawSpineText: strings.TrimSpace(cand.RawSpineText),
			Title:        strings.TrimSpace(cand.Title),
			Subtitle:     strings.TrimSpace(cand.Subtitle),
			SeriesName:   strings.TrimSpace(cand.SeriesName),
			VolumeNumber: strings.TrimSpace(cand.VolumeNumber),
			Authors:      strings.TrimSpace(cand.Authors),
			Illustrators: strings.TrimSpace(cand.Illustrators),
			Publisher:    strings.TrimSpace(cand.Publisher),
			ItemType:     normalizeItemType(cand.ItemType),
			Language:     strings.ToLower(strings.TrimSpace(cand.Language)),
			ISBN:         cleanISBN(cand.ISBN),
			Confidence:   conf,
			Status:       "pending",
			CreatedAt:    now,
			UpdatedAt:    now,
		})
		if err != nil {
			bw.End()
			s.deleteScanCandidateRefs(ctx, writtenRefs)
			return nil, fmt.Errorf("enqueue scan candidate write: %w", err)
		}
		writtenRefs = append(writtenRefs, ref)
		jobs = append(jobs, job)
	}
	bw.End()
	for _, job := range jobs {
		if _, err := job.Results(); err != nil {
			s.deleteScanCandidateRefs(ctx, writtenRefs)
			return nil, fmt.Errorf("write scan candidate: %w", err)
		}
	}

	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, gErr := tx.Get(sessRef)
		if gErr != nil {
			if status.Code(gErr) == codes.NotFound {
				return ErrNotFound
			}
			return gErr
		}
		var cur fsScanSessionDoc
		if dErr := snap.DataTo(&cur); dErr != nil {
			return dErr
		}
		if tErr := s.checkScanSessionTransition(cur.Status, statusStr); tErr != nil {
			return tErr
		}
		return tx.Update(sessRef, []firestore.Update{
			{Path: "status", Value: statusStr},
			{Path: "error_message", Value: errMsg},
			{Path: "total_candidates", Value: len(candidates)},
			{Path: "pending_count", Value: len(candidates)},
			{Path: "confirmed_count", Value: 0},
			{Path: "skipped_count", Value: 0},
			{Path: "updated_at", Value: now},
		})
	})
	if err != nil {
		s.deleteScanCandidateRefs(ctx, writtenRefs)
		return nil, err
	}
	s.invalidateUser(ctx)
	return s.GetScanSession(ctx, sessionID)
}

func (s *FirestoreStore) AddScanCandidate(ctx context.Context, sessionID string, cand ScanCandidateInput) (*ScanCandidate, error) {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return nil, err
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	sessRef := c.Doc(sessionID)
	if _, err := sessRef.Get(ctx); err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	candCol := sessRef.Collection("candidates")
	existing, err := candCol.Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	maxPos := 0
	for _, snap := range existing {
		var d fsScanCandidateDoc
		if snap.DataTo(&d) == nil && d.Position > maxPos {
			maxPos = d.Position
		}
	}
	pos := cand.Position
	if pos <= 0 {
		pos = maxPos + 1
	}
	cid := newID()
	now := nowRFC3339()
	_, err = candCol.Doc(cid).Set(ctx, fsScanCandidateDoc{
		ID:           cid,
		SessionID:    sessionID,
		Position:     pos,
		BoxYMin:      cand.BoxYMin,
		BoxXMin:      cand.BoxXMin,
		BoxYMax:      cand.BoxYMax,
		BoxXMax:      cand.BoxXMax,
		RawSpineText: strings.TrimSpace(cand.RawSpineText),
		Title:        strings.TrimSpace(cand.Title),
		Subtitle:     strings.TrimSpace(cand.Subtitle),
		SeriesName:   strings.TrimSpace(cand.SeriesName),
		VolumeNumber: strings.TrimSpace(cand.VolumeNumber),
		Authors:      strings.TrimSpace(cand.Authors),
		Illustrators: strings.TrimSpace(cand.Illustrators),
		Publisher:    strings.TrimSpace(cand.Publisher),
		ItemType:     normalizeItemType(cand.ItemType),
		Language:     strings.ToLower(strings.TrimSpace(cand.Language)),
		ISBN:         cleanISBN(cand.ISBN),
		Confidence:   "high",
		Status:       "pending",
		CreatedAt:    now,
		UpdatedAt:    now,
	})
	if err != nil {
		return nil, err
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	_ = s.refreshScanSessionStatus(refreshCtx, sessionID)
	cancel()
	return s.GetScanCandidate(ctx, sessionID, cid)
}

func fsSessionDocToScanSession(d fsScanSessionDoc) ScanSession {
	ss := ScanSession{
		ID:                d.ID,
		ImagePath:         d.ImagePath,
		ImageURL:          "/api/scans/" + d.ID + "/image",
		ImageMime:         d.ImageMime,
		ImageWidth:        d.ImageWidth,
		ImageHeight:       d.ImageHeight,
		DefaultLocationID: d.DefaultLocationID,
		Status:            d.Status,
		ErrorMessage:      d.ErrorMessage,
		ModelUsed:         d.ModelUsed,
		TotalCandidates:   d.TotalCandidates,
		PendingCount:      d.PendingCount,
		ConfirmedCount:    d.ConfirmedCount,
		SkippedCount:      d.SkippedCount,
		CreatedAt:         d.CreatedAt,
		UpdatedAt:         d.UpdatedAt,
	}
	if trimmed := strings.TrimSpace(d.TriageJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Triage = json.RawMessage(trimmed)
	}
	if trimmed := strings.TrimSpace(d.ProgressJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Progress = json.RawMessage(trimmed)
	}
	return ss
}

func (s *FirestoreStore) ListScanSessions(ctx context.Context, limit int) ([]ScanSession, error) {
	if limit <= 0 {
		limit = 20
	} else if limit > MaxListScanSessionsLimit {
		limit = MaxListScanSessionsLimit
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	snaps, err := c.OrderBy("created_at", firestore.Desc).Limit(limit).Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	out := make([]ScanSession, 0, len(snaps))
	for _, snap := range snaps {
		var d fsScanSessionDoc
		if err := snap.DataTo(&d); err != nil {
			return nil, err
		}
		if d.ID == "" {
			d.ID = snap.Ref.ID
		}
		out = append(out, fsSessionDocToScanSession(d))
	}
	return out, nil
}

func (s *FirestoreStore) GetScanSession(ctx context.Context, id string) (*ScanSession, error) {
	if err := validateTenantAndDocKey(ctx, id, "scan session ID"); err != nil {
		return nil, err
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	snap, err := c.Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d fsScanSessionDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	if d.ID == "" {
		d.ID = snap.Ref.ID
	}
	ss := &ScanSession{
		ID:                d.ID,
		ImagePath:         d.ImagePath,
		ImageURL:          "/api/scans/" + d.ID + "/image",
		ImageMime:         d.ImageMime,
		ImageWidth:        d.ImageWidth,
		ImageHeight:       d.ImageHeight,
		DefaultLocationID: d.DefaultLocationID,
		Status:            d.Status,
		ErrorMessage:      d.ErrorMessage,
		ModelUsed:         d.ModelUsed,
		Candidates:        []ScanCandidate{},
		CreatedAt:         d.CreatedAt,
		UpdatedAt:         d.UpdatedAt,
	}
	if trimmed := strings.TrimSpace(d.TriageJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Triage = json.RawMessage(trimmed)
	}
	if trimmed := strings.TrimSpace(d.ProgressJSON); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Progress = json.RawMessage(trimmed)
	}

	candSnaps, err := snap.Ref.Collection("candidates").OrderBy("position", firestore.Asc).Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	for _, cs := range candSnaps {
		var cd fsScanCandidateDoc
		if err := cs.DataTo(&cd); err != nil {
			return nil, err
		}
		cItem := fsDocToCandidate(cd)
		ss.Candidates = append(ss.Candidates, cItem)
		ss.TotalCandidates++
		switch cItem.Status {
		case "pending":
			ss.PendingCount++
		case "confirmed":
			ss.ConfirmedCount++
		case "skipped":
			ss.SkippedCount++
		}
	}
	return ss, nil
}

func (s *FirestoreStore) GetScanCandidate(ctx context.Context, sessionID, candidateID string) (*ScanCandidate, error) {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return nil, err
	}
	if !isValidFirestoreDocKey(candidateID) {
		return nil, fmt.Errorf("%w: invalid scan candidate ID", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return nil, err
	}
	snap, err := c.Doc(sessionID).Collection("candidates").Doc(candidateID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var cd fsScanCandidateDoc
	if err := snap.DataTo(&cd); err != nil {
		return nil, err
	}
	out := fsDocToCandidate(cd)
	return &out, nil
}

func (s *FirestoreStore) ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited ItemInput) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	if !isValidFirestoreDocKey(candidateID) {
		return fmt.Errorf("%w: invalid scan candidate ID", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	_, err = c.Doc(sessionID).Collection("candidates").Doc(candidateID).Update(ctx, []firestore.Update{
		{Path: "status", Value: "confirmed"},
		{Path: "confirmed_item_id", Value: itemID},
		{Path: "title", Value: strings.TrimSpace(edited.Title)},
		{Path: "subtitle", Value: strings.TrimSpace(edited.Subtitle)},
		{Path: "series_name", Value: strings.TrimSpace(edited.SeriesName)},
		{Path: "volume_number", Value: strings.TrimSpace(edited.VolumeNumber)},
		{Path: "authors", Value: strings.TrimSpace(edited.Authors)},
		{Path: "illustrators", Value: strings.TrimSpace(edited.Illustrators)},
		{Path: "publisher", Value: strings.TrimSpace(edited.Publisher)},
		{Path: "item_type", Value: normalizeItemType(edited.ItemType)},
		{Path: "language", Value: strings.ToLower(strings.TrimSpace(edited.Language))},
		{Path: "isbn", Value: pickCandidateISBN(edited)},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.refreshScanSessionStatus(refreshCtx, sessionID)
}

// ConfirmScanCandidatesBatch updates all confirmed candidate documents via BulkWriter
// and refreshes the parent scan session counts once at the end, avoiding O(N^2) reads.
func (s *FirestoreStore) ConfirmScanCandidatesBatch(ctx context.Context, sessionID string, confirms []ScanCandidateConfirm) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	if len(confirms) == 0 {
		return nil
	}
	for _, cf := range confirms {
		if !isValidFirestoreDocKey(cf.CandidateID) {
			return fmt.Errorf("%w: invalid scan candidate ID", ErrInvalid)
		}
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	candCol := c.Doc(sessionID).Collection("candidates")
	bw := s.client.BulkWriter(ctx)
	jobs := make([]*firestore.BulkWriterJob, 0, len(confirms))
	now := nowRFC3339()
	for _, cf := range confirms {
		job, jErr := bw.Update(candCol.Doc(cf.CandidateID), []firestore.Update{
			{Path: "status", Value: "confirmed"},
			{Path: "confirmed_item_id", Value: cf.ItemID},
			{Path: "title", Value: strings.TrimSpace(cf.Edited.Title)},
			{Path: "subtitle", Value: strings.TrimSpace(cf.Edited.Subtitle)},
			{Path: "series_name", Value: strings.TrimSpace(cf.Edited.SeriesName)},
			{Path: "volume_number", Value: strings.TrimSpace(cf.Edited.VolumeNumber)},
			{Path: "authors", Value: strings.TrimSpace(cf.Edited.Authors)},
			{Path: "illustrators", Value: strings.TrimSpace(cf.Edited.Illustrators)},
			{Path: "publisher", Value: strings.TrimSpace(cf.Edited.Publisher)},
			{Path: "item_type", Value: normalizeItemType(cf.Edited.ItemType)},
			{Path: "language", Value: strings.ToLower(strings.TrimSpace(cf.Edited.Language))},
			{Path: "isbn", Value: pickCandidateISBN(cf.Edited)},
			{Path: "updated_at", Value: now},
		})
		if jErr != nil {
			bw.End()
			if len(jobs) > 0 {
				refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = s.refreshScanSessionStatus(refreshCtx, sessionID)
				cancel()
			}
			return fmt.Errorf("enqueue batch candidate confirm: %w", jErr)
		}
		jobs = append(jobs, job)
	}
	bw.End()
	var (
		firstErr     error
		notFoundErr  error
		anySucceeded bool
	)
	for _, job := range jobs {
		if _, jErr := job.Results(); jErr != nil {
			mapped := mapBatchConfirmJobError(jErr)
			if errors.Is(mapped, ErrNotFound) && notFoundErr == nil {
				notFoundErr = mapped
			}
			if firstErr == nil {
				firstErr = mapped
			}
			continue
		}
		anySucceeded = true
	}
	if firstErr != nil {
		if anySucceeded {
			refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = s.refreshScanSessionStatus(refreshCtx, sessionID)
			cancel()
		}
		if notFoundErr != nil {
			return notFoundErr
		}
		return firstErr
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.refreshScanSessionStatus(refreshCtx, sessionID)
}

func mapBatchConfirmJobError(jErr error) error {
	if jErr == nil {
		return nil
	}
	if status.Code(jErr) == codes.NotFound {
		return fmt.Errorf("batch candidate confirm: %w", ErrNotFound)
	}
	return fmt.Errorf("batch candidate confirm: %w", jErr)
}

func (s *FirestoreStore) SetScanCandidateStatus(ctx context.Context, sessionID, candidateID, statusStr string) error {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return err
	}
	if !isValidFirestoreDocKey(candidateID) {
		return fmt.Errorf("%w: invalid scan candidate ID", ErrInvalid)
	}
	if statusStr != "skipped" && statusStr != "pending" {
		return fmt.Errorf("%w: invalid candidate status", ErrInvalid)
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	_, err = c.Doc(sessionID).Collection("candidates").Doc(candidateID).Update(ctx, []firestore.Update{
		{Path: "status", Value: statusStr},
		{Path: "updated_at", Value: nowRFC3339()},
	})
	if status.Code(err) == codes.NotFound {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.refreshScanSessionStatus(refreshCtx, sessionID)
}

func (s *FirestoreStore) DeleteScanSession(ctx context.Context, sessionID string) (string, error) {
	if err := validateTenantAndDocKey(ctx, sessionID, "scan session ID"); err != nil {
		return "", err
	}
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return "", err
	}
	ref := c.Doc(sessionID)
	snap, err := ref.Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return "", ErrNotFound
		}
		return "", err
	}
	var d fsScanSessionDoc
	_ = snap.DataTo(&d)

	candSnaps, err := ref.Collection("candidates").Documents(ctx).GetAll()
	if err != nil {
		return "", err
	}
	if len(candSnaps) > 0 {
		bw := s.client.BulkWriter(ctx)
		jobs := make([]*firestore.BulkWriterJob, 0, len(candSnaps))
		for _, cs := range candSnaps {
			job, err := bw.Delete(cs.Ref)
			if err != nil {
				bw.End()
				return "", fmt.Errorf("enqueue scan candidate delete: %w", err)
			}
			jobs = append(jobs, job)
		}
		bw.End()
		for _, job := range jobs {
			if _, err := job.Results(); err != nil {
				return "", fmt.Errorf("delete scan candidate: %w", err)
			}
		}
	}
	if _, err := ref.Delete(ctx); err != nil {
		return "", err
	}
	s.invalidateUser(ctx)
	return d.ImagePath, nil
}

func (s *FirestoreStore) refreshScanSessionStatus(ctx context.Context, sessionID string) error {
	c, err := s.col(ctx, "scan_sessions")
	if err != nil {
		return err
	}
	ref := c.Doc(sessionID)
	var updated bool
	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		updated = false
		snap, gErr := tx.Get(ref)
		if gErr != nil {
			return gErr
		}
		var d fsScanSessionDoc
		if dErr := snap.DataTo(&d); dErr != nil {
			return dErr
		}
		if d.Status == "failed" {
			return nil
		}
		candSnaps, qErr := tx.Documents(ref.Collection("candidates")).GetAll()
		if qErr != nil {
			return qErr
		}
		total := len(candSnaps)
		pending := 0
		confirmed := 0
		skipped := 0
		for _, cs := range candSnaps {
			var cd fsScanCandidateDoc
			if cs.DataTo(&cd) == nil {
				switch cd.Status {
				case "pending":
					pending++
				case "confirmed":
					confirmed++
				case "skipped":
					skipped++
				}
			}
		}
		newStatus := "reviewing"
		if total > 0 && pending == 0 {
			newStatus = "completed"
		}
		updated = true
		return tx.Update(ref, []firestore.Update{
			{Path: "status", Value: newStatus},
			{Path: "total_candidates", Value: total},
			{Path: "pending_count", Value: pending},
			{Path: "confirmed_count", Value: confirmed},
			{Path: "skipped_count", Value: skipped},
			{Path: "updated_at", Value: nowRFC3339()},
		})
	})
	if err == nil && updated {
		s.invalidateUser(ctx)
	}
	return err
}

func isSafeCacheLang(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

const maxCatalogCacheISBNLen = 32

func isValidFirestoreDocKey(key string) bool {
	if len(key) == 0 || len(key) > 256 || !utf8.ValidString(key) || key == "." || key == ".." {
		return false
	}
	if strings.ContainsAny(key, `/\`) {
		return false
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func catalogCacheDocID(isbn13, lang string) string {
	isbn := cleanISBN(isbn13)
	if isbn == "" || len(isbn) > maxCatalogCacheISBNLen {
		return ""
	}
	l := strings.ToLower(strings.TrimSpace(lang))
	if !isSafeCacheLang(l) {
		l = "any"
	}
	return isbn + "_" + l
}

// GetCatalogCache retrieves globally cached ISBN-13 enrichment metadata across tenants.
func (s *FirestoreStore) GetCatalogCache(ctx context.Context, isbn13, lang string) (*CatalogCacheEntry, error) {
	if s == nil || s.client == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := catalogCacheDocID(isbn13, lang)
	if key == "" {
		return nil, nil
	}
	snap, err := s.client.Collection("catalog_cache").Doc(key).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	var ent CatalogCacheEntry
	if err := snap.DataTo(&ent); err != nil {
		return nil, nil
	}
	return &ent, nil
}

func sanitizeCatalogCacheEntry(entry CatalogCacheEntry) (CatalogCacheEntry, string) {
	key := catalogCacheDocID(entry.ISBN13, entry.Language)
	if key == "" {
		return entry, ""
	}
	entry.Key = key
	entry.ISBN13 = cleanISBN(entry.ISBN13)
	lang := strings.ToLower(strings.TrimSpace(entry.Language))
	if !isSafeCacheLang(lang) {
		lang = "any"
	}
	entry.Language = lang
	if entry.CoverPath != "" && !strings.HasPrefix(entry.CoverPath, "shared:") {
		entry.CoverPath = ""
		entry.CoverSourceURL = ""
	}
	entry.PublishedYear = cloneIntPtr(entry.PublishedYear)
	entry.PageCount = cloneIntPtr(entry.PageCount)
	entry.UpdatedAt = nowRFC3339()
	return entry, key
}

// PutCatalogCache stores globally reusable public ISBN-13 metadata/cover references
// using a transaction that never overwrites existing verified fields.
func (s *FirestoreStore) PutCatalogCache(ctx context.Context, entry CatalogCacheEntry) error {
	if s == nil || s.client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entry, key := sanitizeCatalogCacheEntry(entry)
	if key == "" {
		return nil
	}

	ref := s.client.Collection("catalog_cache").Doc(key)
	return s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return tx.Create(ref, entry)
			}
			return err
		}
		var existing CatalogCacheEntry
		if dErr := snap.DataTo(&existing); dErr != nil {
			return tx.Set(ref, entry)
		}
		changed := false
		if existing.CoverPath == "" && strings.HasPrefix(entry.CoverPath, "shared:") {
			existing.CoverPath = entry.CoverPath
			existing.CoverSourceURL = entry.CoverSourceURL
			changed = true
		}
		if existing.Summary == "" && entry.Summary != "" {
			existing.Summary = entry.Summary
			changed = true
		}
		if existing.Publisher == "" && entry.Publisher != "" {
			existing.Publisher = entry.Publisher
			changed = true
		}
		if existing.PublishedYear == nil && entry.PublishedYear != nil {
			existing.PublishedYear = entry.PublishedYear
			changed = true
		}
		if existing.PageCount == nil && entry.PageCount != nil {
			existing.PageCount = entry.PageCount
			changed = true
		}
		if !changed {
			return nil
		}
		existing.UpdatedAt = nowRFC3339()
		return tx.Set(ref, existing)
	})
}

// IncrementQuotaIfUnderLimit atomically increments a per-user quota setting in Firestore
// if current count < limit. A limit <= 0 fails closed.
func parseQuotaSettingValue(key, raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("corrupt quota value for %q", key)
	}
	return parsed, nil
}

func parseDailyCapValue(key, expectedDay, storedDay string, count int) (int, error) {
	if storedDay != expectedDay {
		return 0, nil
	}
	if count < 0 {
		return 0, fmt.Errorf("corrupt daily counter value for %q", key)
	}
	return count, nil
}

// IncrementQuotaIfUnderLimit atomically increments a per-user quota setting in Firestore
// if current count < limit. A limit <= 0 or a corrupt/negative stored value fails closed.
func (s *FirestoreStore) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	if s == nil {
		return 0, false, errors.New("firestore client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !isValidFirestoreDocKey(key) {
		return 0, false, fmt.Errorf("%w: invalid quota key", ErrInvalid)
	}
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return 0, false, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return 0, false, ErrInvalid
	}
	if s.client == nil {
		return 0, false, errors.New("firestore client is nil")
	}
	if limit <= 0 {
		curStr, err := s.GetSetting(ctx, key)
		if err != nil {
			return 0, false, err
		}
		cur, parseErr := parseQuotaSettingValue(key, curStr)
		if parseErr != nil {
			return 0, false, parseErr
		}
		return cur, false, nil
	}
	c, err := s.col(ctx, "settings")
	if err != nil {
		return 0, false, err
	}
	ref := c.Doc(key)
	var newVal int
	var allowed bool
	err = s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		cur := 0
		if err != nil {
			if status.Code(err) != codes.NotFound {
				return err
			}
		} else {
			var doc struct {
				Value string `firestore:"value"`
			}
			if dErr := snap.DataTo(&doc); dErr != nil {
				newVal = limit
				allowed = false
				return fmt.Errorf("corrupt quota value for %q: %w", key, dErr)
			}
			parsed, cErr := parseQuotaSettingValue(key, doc.Value)
			if cErr != nil {
				newVal = limit
				allowed = false
				return cErr
			}
			cur = parsed
		}
		if cur >= limit {
			newVal = cur
			allowed = false
			return nil
		}
		newVal = cur + 1
		allowed = true
		return tx.Set(ref, map[string]any{
			"value":      strconv.Itoa(newVal),
			"updated_at": nowRFC3339(),
		})
	})
	if err != nil {
		return newVal, false, err
	}
	return newVal, allowed, nil
}

// ReserveGlobalDailyCap atomically increments a global daily cap document in Firestore
// if count for day < capLimit. A capLimit <= 0 or a corrupt/negative stored counter fails closed.
func (s *FirestoreStore) ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (bool, error) {
	if s == nil {
		return false, errors.New("firestore client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !isValidFirestoreDocKey(key) {
		return false, fmt.Errorf("%w: invalid daily counter key", ErrInvalid)
	}
	if s.client == nil {
		return false, errors.New("firestore client is nil")
	}
	if capLimit <= 0 {
		return false, nil
	}
	ref := s.client.Collection("_quotas").Doc(key)
	var allowed bool
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		cur := 0
		if err != nil {
			if status.Code(err) != codes.NotFound {
				return err
			}
		} else {
			var doc struct {
				Day   string `firestore:"day"`
				Count int    `firestore:"count"`
			}
			if dErr := snap.DataTo(&doc); dErr != nil {
				allowed = false
				return fmt.Errorf("corrupt daily counter value for %q: %w", key, dErr)
			}
			parsed, cErr := parseDailyCapValue(key, day, doc.Day, doc.Count)
			if cErr != nil {
				allowed = false
				return cErr
			}
			cur = parsed
		}
		if cur >= capLimit {
			allowed = false
			return nil
		}
		allowed = true
		return tx.Set(ref, map[string]any{
			"day":        day,
			"count":      cur + 1,
			"updated_at": nowRFC3339(),
		})
	})
	if err != nil {
		return false, err
	}
	return allowed, nil
}
