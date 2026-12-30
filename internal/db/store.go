package db

import "context"

// Store defines the persistence contract implemented by SQLiteStore and FirestoreStore.
type Store interface {
	Backend() string
	Close() error
	Ping(ctx context.Context) error
	BackupTo(ctx context.Context, destPath string) error

	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
	GetStats(ctx context.Context) (Stats, error)

	CreateItem(ctx context.Context, in ItemInput) (*Item, error)
	BulkImportItems(ctx context.Context, rows []ImportItemRow) (BulkImportResult, error)
	UpdateItem(ctx context.Context, id string, in ItemInput) (*Item, error)
	DeleteItem(ctx context.Context, id string) error
	SetItemEnrichment(ctx context.Context, id, coverPath, coverSourceURL, summary, isbn10, isbn13, publisher string, year, pageCount *int, status, errMsg string) error
	SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error
	ClearItemCover(ctx context.Context, id string) error
	LoanItem(ctx context.Context, id, loanedTo, dueAt string) (*Item, error)
	ReturnItem(ctx context.Context, id string) (*Item, error)
	GetItem(ctx context.Context, id string) (*Item, error)
	ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error)
	ListItemsNeedingEnrichment(ctx context.Context, limit int) ([]string, error)
	ListItemSignatures(ctx context.Context) ([]ItemSignature, error)

	ListSeries(ctx context.Context) ([]Series, error)
	GetSeries(ctx context.Context, id string) (*Series, error)
	UpdateSeries(ctx context.Context, id, itemType, publisher string, expectedTotal *int, notes string) (*Series, error)

	ListLocations(ctx context.Context) ([]Location, error)
	GetLocation(ctx context.Context, id string) (*Location, error)
	CreateLocation(ctx context.Context, name, description, parentID string) (*Location, error)
	UpdateLocation(ctx context.Context, id, name, description, parentID string) (*Location, error)
	DeleteLocation(ctx context.Context, id string) error

	ListLabels(ctx context.Context) ([]Label, error)
	GetLabel(ctx context.Context, id string) (*Label, error)
	CreateLabel(ctx context.Context, name, color string) (*Label, error)
	UpdateLabel(ctx context.Context, id, name, color string) (*Label, error)
	DeleteLabel(ctx context.Context, id string) error

	CreateScanSession(ctx context.Context, imagePath, imageMime string, width, height int, defaultLocationID, modelUsed string) (*ScanSession, error)
	SetScanImagePath(ctx context.Context, sessionID, imagePath string) error
	SetScanTriage(ctx context.Context, sessionID, triageJSON string) error
	SetScanProgress(ctx context.Context, sessionID, progressJSON string) error
	SaveScanResults(ctx context.Context, sessionID, status, errMsg string, candidates []ScanCandidateInput) (*ScanSession, error)
	AddScanCandidate(ctx context.Context, sessionID string, c ScanCandidateInput) (*ScanCandidate, error)
	ListScanSessions(ctx context.Context, limit int) ([]ScanSession, error)
	GetScanSession(ctx context.Context, id string) (*ScanSession, error)
	GetScanCandidate(ctx context.Context, sessionID, candidateID string) (*ScanCandidate, error)
	ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited ItemInput) error
	SetScanCandidateStatus(ctx context.Context, sessionID, candidateID, status string) error
	DeleteScanSession(ctx context.Context, sessionID string) (string, error)

	GetCatalogCache(ctx context.Context, isbn13, lang string) (*CatalogCacheEntry, error)
	PutCatalogCache(ctx context.Context, entry CatalogCacheEntry) error
}

// AtomicQuotaStore is an optional extension of Store providing multi-instance atomic
// quota and global daily cap reservations backed by database transactions.
type AtomicQuotaStore interface {
	IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (newVal int, allowed bool, err error)
	ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (allowed bool, err error)
}

// ScanCandidateConfirm describes one candidate confirmation in a batch confirm operation.
type ScanCandidateConfirm struct {
	CandidateID string
	ItemID      string
	Edited      ItemInput
}

// BatchScanStore is an optional extension of Store for batch scan candidate confirmation
// without per-item session status recalculation.
type BatchScanStore interface {
	ConfirmScanCandidatesBatch(ctx context.Context, sessionID string, confirms []ScanCandidateConfirm) error
}
