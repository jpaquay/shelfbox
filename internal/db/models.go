package db

import "encoding/json"

import "errors"

var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrInvalid      = errors.New("invalid input")
	ErrUnauthorized = errors.New("unauthorized")
	ErrUnsupported  = errors.New("unsupported")
)

type Location struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ParentID    string `json:"parent_id,omitempty"`
	Path        string `json:"path,omitempty"`
	DirectCount int    `json:"direct_count"`
	TotalCount  int    `json:"total_count"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type Label struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	ItemCount int    `json:"item_count"`
	CreatedAt string `json:"created_at"`
}

type Series struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ItemType        string `json:"item_type"`
	Publisher       string `json:"publisher"`
	ExpectedTotal   *int   `json:"expected_total,omitempty"`
	Notes           string `json:"notes"`
	OwnedCount      int    `json:"owned_count"`
	WishlistCount   int    `json:"wishlist_count"`
	OwnedVolumes    []int  `json:"owned_volumes"`
	WishlistVolumes []int  `json:"wishlist_volumes"`
	MissingVolumes  []int  `json:"missing_volumes"`
	MaxVolume       int    `json:"max_volume"`
	CoverItemID     string `json:"cover_item_id,omitempty"`
	CoverURL        string `json:"cover_url,omitempty"`
	Items           []Item `json:"items,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

type Item struct {
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Subtitle        string   `json:"subtitle"`
	ItemType        string   `json:"item_type"`
	SeriesID        string   `json:"series_id,omitempty"`
	SeriesName      string   `json:"series_name"`
	VolumeNumber    string   `json:"volume_number"`
	VolumeNumSort   *float64 `json:"volume_num_sort,omitempty"`
	Authors         string   `json:"authors"`
	Illustrators    string   `json:"illustrators"`
	Publisher       string   `json:"publisher"`
	PublishedYear   *int     `json:"published_year,omitempty"`
	ISBN10          string   `json:"isbn10"`
	ISBN13          string   `json:"isbn13"`
	Language        string   `json:"language"`
	PageCount       *int     `json:"page_count,omitempty"`
	Summary         string   `json:"summary"`
	Notes           string   `json:"notes"`
	LocationID      string   `json:"location_id,omitempty"`
	LocationPath    string   `json:"location_path,omitempty"`
	ReadingStatus   string   `json:"reading_status"`
	Rating          int      `json:"rating"`
	LoanedTo        string   `json:"loaned_to"`
	LoanedAt        string   `json:"loaned_at"`
	LoanDueAt       string   `json:"loan_due_at"`
	CoverPath       string   `json:"cover_path,omitempty"`
	CoverURL        string   `json:"cover_url,omitempty"`
	CoverSourceURL  string   `json:"cover_source_url,omitempty"`
	EnrichStatus    string   `json:"enrich_status"`
	EnrichError     string   `json:"enrich_error,omitempty"`
	ScanCandidateID string   `json:"scan_candidate_id,omitempty"`
	Labels          []Label  `json:"labels"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

type ItemInput struct {
	Title           string   `json:"title"`
	Subtitle        string   `json:"subtitle"`
	ItemType        string   `json:"item_type"`
	SeriesName      string   `json:"series_name"`
	VolumeNumber    string   `json:"volume_number"`
	Authors         string   `json:"authors"`
	Illustrators    string   `json:"illustrators"`
	Publisher       string   `json:"publisher"`
	PublishedYear   *int     `json:"published_year"`
	ISBN10          string   `json:"isbn10"`
	ISBN13          string   `json:"isbn13"`
	Language        string   `json:"language"`
	PageCount       *int     `json:"page_count"`
	Summary         string   `json:"summary"`
	Notes           string   `json:"notes"`
	LocationID      string   `json:"location_id"`
	ReadingStatus   string   `json:"reading_status"`
	Rating          int      `json:"rating"`
	LoanedTo        string   `json:"loaned_to"`
	LoanedAt        string   `json:"loaned_at"`
	LoanDueAt       string   `json:"loan_due_at"`
	CoverSourceURL  string   `json:"cover_source_url"`
	EnrichStatus    string   `json:"enrich_status"`
	ScanCandidateID string   `json:"scan_candidate_id"`
	LabelIDs        []string `json:"label_ids"`
}

type ItemFilter struct {
	Query         string
	LocationID    string
	LabelID       string
	ItemType      string
	ReadingStatus string
	CoverStatus   string
	Loaned        *bool
	SeriesID      string
	Sort          string
	Limit         int
	Offset        int
}

type ScanSession struct {
	ID                string          `json:"id"`
	ImagePath         string          `json:"-"`
	ImageURL          string          `json:"image_url"`
	ImageMime         string          `json:"image_mime"`
	ImageWidth        int             `json:"image_width"`
	ImageHeight       int             `json:"image_height"`
	DefaultLocationID string          `json:"default_location_id,omitempty"`
	Status            string          `json:"status"`
	ErrorMessage      string          `json:"error_message,omitempty"`
	ModelUsed         string          `json:"model_used"`
	Triage            json.RawMessage `json:"triage,omitempty"`
	Progress          json.RawMessage `json:"progress,omitempty"`
	TotalCandidates   int             `json:"total_candidates"`
	PendingCount      int             `json:"pending_count"`
	ConfirmedCount    int             `json:"confirmed_count"`
	SkippedCount      int             `json:"skipped_count"`
	Candidates        []ScanCandidate `json:"candidates,omitempty"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
}

type ScanCandidate struct {
	ID              string `json:"id"`
	SessionID       string `json:"session_id"`
	Position        int    `json:"position"`
	BoxYMin         int    `json:"box_ymin"`
	BoxXMin         int    `json:"box_xmin"`
	BoxYMax         int    `json:"box_ymax"`
	BoxXMax         int    `json:"box_xmax"`
	RawSpineText    string `json:"raw_spine_text"`
	Title           string `json:"title"`
	Subtitle        string `json:"subtitle"`
	SeriesName      string `json:"series_name"`
	VolumeNumber    string `json:"volume_number"`
	Authors         string `json:"authors"`
	Illustrators    string `json:"illustrators"`
	Publisher       string `json:"publisher"`
	ItemType        string `json:"item_type"`
	Language        string `json:"language"`
	ISBN            string `json:"isbn"`
	Confidence      string `json:"confidence"`
	Status          string `json:"status"`
	ConfirmedItemID string `json:"confirmed_item_id,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

type Stats struct {
	TotalItems       int `json:"total_items"`
	BooksCount       int `json:"books_count"`
	ComicsCount      int `json:"comics_count"`
	SeriesCount      int `json:"series_count"`
	LocationsCount   int `json:"locations_count"`
	LoanedCount      int `json:"loaned_count"`
	WishlistCount    int `json:"wishlist_count"`
	MissingCovers    int `json:"missing_covers"`
	MissingSummaries int `json:"missing_summaries"`
	PendingScans     int `json:"pending_scans"`
}

// CatalogCacheEntry caches public ISBN-13 enrichment metadata globally across tenants.
type CatalogCacheEntry struct {
	Key            string `json:"key"`
	ISBN13         string `json:"isbn13"`
	Language       string `json:"language"`
	CoverPath      string `json:"cover_path"`
	CoverSourceURL string `json:"cover_source_url"`
	Summary        string `json:"summary"`
	Publisher      string `json:"publisher"`
	PublishedYear  *int   `json:"published_year,omitempty"`
	PageCount      *int   `json:"page_count,omitempty"`
	UpdatedAt      string `json:"updated_at"`
}
