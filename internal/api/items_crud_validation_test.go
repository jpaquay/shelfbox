package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/web"
)

func TestItemCRUDHTTPValidationEdgeCases(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		AuthMode:  "none",
	}
	ctx := context.Background()
	store, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("Open DB: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. POST /api/items validation edge cases
	postCases := []struct {
		name       string
		payload    string
		wantStatus int
	}{
		{
			name:       "empty JSON object",
			payload:    `{}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty title string",
			payload:    `{"title":""}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace only title",
			payload:    `{"title":"   \t\n  "}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON syntax",
			payload:    `{"title": "Unfinished`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "valid minimum payload",
			payload:    `{"title":"Valid Book"}`,
			wantStatus: http.StatusCreated,
		},
	}

	var createdItemID string
	for _, tc := range postCases {
		t.Run("POST /api/items "+tc.name, func(t *testing.T) {
			res, err := http.Post(ts.URL+"/api/items", "application/json", strings.NewReader(tc.payload))
			if err != nil {
				t.Fatalf("POST /api/items: %v", err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusCreated {
				var item db.Item
				if err := json.NewDecoder(res.Body).Decode(&item); err != nil {
					t.Fatalf("decode created item: %v", err)
				}
				if item.ID == "" || item.Title != "Valid Book" {
					t.Fatalf("unexpected item data: %+v", item)
				}
				createdItemID = item.ID
			}
		})
	}

	if createdItemID == "" {
		t.Fatal("expected at least one item to be created for subsequent tests")
	}

	// 2. GET /api/items/{id} edge cases
	t.Run("GET /api/items/{id}", func(t *testing.T) {
		// Non-existent ID returns 404
		res, err := http.Get(ts.URL + "/api/items/non-existent-uuid-99999")
		if err != nil {
			t.Fatalf("GET non-existent: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET non-existent status = %d, want 404", res.StatusCode)
		}

		// Existing ID returns 200
		res, err = http.Get(ts.URL + "/api/items/" + createdItemID)
		if err != nil {
			t.Fatalf("GET existing: %v", err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET existing status = %d, want 200", res.StatusCode)
		}
		var item db.Item
		_ = json.NewDecoder(res.Body).Decode(&item)
		if item.ID != createdItemID {
			t.Fatalf("item ID = %q, want %q", item.ID, createdItemID)
		}
	})

	// 3. PUT /api/items/{id} validation edge cases
	putCases := []struct {
		name       string
		id         string
		payload    string
		wantStatus int
	}{
		{
			name:       "empty title on existing item",
			id:         createdItemID,
			payload:    `{"title":""}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace title on existing item",
			id:         createdItemID,
			payload:    `{"title":"   "}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON on existing item",
			id:         createdItemID,
			payload:    `{not-valid-json`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "valid update on non-existent item",
			id:         "non-existent-id-88888",
			payload:    `{"title":"Updated Title"}`,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "valid update on existing item",
			id:         createdItemID,
			payload:    `{"title":"Updated Valid Book","rating":4,"reading_status":"reading"}`,
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range putCases {
		t.Run("PUT /api/items "+tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/items/"+tc.id, strings.NewReader(tc.payload))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			res.Body.Close()
			if res.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.wantStatus)
			}
		})
	}

	// 4. POST /api/items/{id}/loan & /return edge cases
	t.Run("Loan and Return API validation", func(t *testing.T) {
		// Empty loaned_to returns 400
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/items/"+createdItemID+"/loan", strings.NewReader(`{"loaned_to":""}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusBadRequest {
			t.Fatalf("Loan empty loaned_to status = %d, want 400 (err=%v)", res.StatusCode, err)
		}
		res.Body.Close()

		// Loan on non-existent item returns 404
		req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/items/non-existent-uuid/loan", strings.NewReader(`{"loaned_to":"Alice"}`))
		req.Header.Set("Content-Type", "application/json")
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusNotFound {
			t.Fatalf("Loan non-existent status = %d, want 404", res.StatusCode)
		}
		res.Body.Close()

		// Valid loan returns 200
		req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/items/"+createdItemID+"/loan", strings.NewReader(`{"loaned_to":"Bob","loan_due_at":"2027-01-01"}`))
		req.Header.Set("Content-Type", "application/json")
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("Valid loan status = %d, want 200", res.StatusCode)
		}
		var loanedItem db.Item
		_ = json.NewDecoder(res.Body).Decode(&loanedItem)
		res.Body.Close()
		if loanedItem.LoanedTo != "Bob" {
			t.Fatalf("LoanedTo = %q, want 'Bob'", loanedItem.LoanedTo)
		}

		// Return on non-existent item returns 404
		req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/items/non-existent-uuid/return", nil)
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusNotFound {
			t.Fatalf("Return non-existent status = %d, want 404", res.StatusCode)
		}
		res.Body.Close()

		// Valid return returns 200
		req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/items/"+createdItemID+"/return", nil)
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("Valid return status = %d, want 200", res.StatusCode)
		}
		var returnedItem db.Item
		_ = json.NewDecoder(res.Body).Decode(&returnedItem)
		res.Body.Close()
		if returnedItem.LoanedTo != "" {
			t.Fatalf("expected empty LoanedTo after return, got %q", returnedItem.LoanedTo)
		}
	})

	// 5. DELETE /api/items/{id} edge cases
	t.Run("DELETE /api/items/{id}", func(t *testing.T) {
		// Non-existent ID returns 404
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/items/non-existent-uuid", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusNotFound {
			t.Fatalf("Delete non-existent status = %d, want 404", res.StatusCode)
		}
		res.Body.Close()

		// Existing ID returns 200
		req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/items/"+createdItemID, nil)
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("Delete existing status = %d, want 200", res.StatusCode)
		}
		res.Body.Close()

		// Subsequent delete returns 404
		req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/items/"+createdItemID, nil)
		res, err = http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusNotFound {
			t.Fatalf("Second delete status = %d, want 404", res.StatusCode)
		}
		res.Body.Close()
	})
}

func TestSearchAPIQueryAndFilterMatrix(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		AuthMode:  "none",
	}
	ctx := context.Background()
	store, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("Open DB: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Seed 2 distinct items
	_, err = store.CreateItem(ctx, db.ItemInput{
		Title:         "Astérix chez les Belges",
		SeriesName:    "Astérix",
		VolumeNumber:  "24",
		Authors:       "René Goscinny",
		ItemType:      "comic",
		ReadingStatus: "read",
	})
	if err != nil {
		t.Fatalf("Create item 1: %v", err)
	}

	_, err = store.CreateItem(ctx, db.ItemInput{
		Title:         "Designing Data-Intensive Applications",
		Authors:       "Martin Kleppmann",
		ItemType:      "book",
		ReadingStatus: "reading",
	})
	if err != nil {
		t.Fatalf("Create item 2: %v", err)
	}

	searchQueries := []struct {
		name       string
		params     url.Values
		wantTotal  int
		wantTitles []string
	}{
		{
			name:       "search by accent-insensitive title query",
			params:     url.Values{"q": {"Belges"}},
			wantTotal:  1,
			wantTitles: []string{"Astérix chez les Belges"},
		},
		{
			name:       "search by author query",
			params:     url.Values{"q": {"Kleppmann"}},
			wantTotal:  1,
			wantTitles: []string{"Designing Data-Intensive Applications"},
		},
		{
			name:       "search with combined filter item_type=comic",
			params:     url.Values{"q": {"Astérix"}, "item_type": {"comic"}},
			wantTotal:  1,
			wantTitles: []string{"Astérix chez les Belges"},
		},
		{
			name:       "search with conflicting filter item_type=book",
			params:     url.Values{"q": {"Astérix"}, "item_type": {"book"}},
			wantTotal:  0,
			wantTitles: nil,
		},
		{
			name:       "search with SQL injection attempt safely returns zero matches",
			params:     url.Values{"q": {"' OR '1'='1"}},
			wantTotal:  0,
			wantTitles: nil,
		},
		{
			name:       "search with pure punctuation safely returns all items",
			params:     url.Values{"q": {"--- *** :::"}},
			wantTotal:  2,
			wantTitles: nil,
		},
		{
			name:       "search with NUL byte in query parameter safely handles tokenization",
			params:     url.Values{"q": {"Asterix\x00Belges"}},
			wantTotal:  1,
			wantTitles: []string{"Astérix chez les Belges"},
		},
	}

	for _, sq := range searchQueries {
		t.Run("GET /api/items "+sq.name, func(t *testing.T) {
			u := fmt.Sprintf("%s/api/items?%s", ts.URL, sq.params.Encode())
			res, err := http.Get(u)
			if err != nil {
				t.Fatalf("GET /api/items: %v", err)
			}
			defer res.Body.Close()

			if res.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(res.Body)
				t.Fatalf("status = %d, want 200, body=%s", res.StatusCode, string(body))
			}

			var payload struct {
				Items []db.Item `json:"items"`
				Total int       `json:"total"`
			}
			if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
				t.Fatalf("decode payload: %v", err)
			}

			if payload.Total != sq.wantTotal {
				t.Fatalf("Total = %d, want %d", payload.Total, sq.wantTotal)
			}
			if len(payload.Items) != sq.wantTotal {
				t.Fatalf("len(Items) = %d, want %d", len(payload.Items), sq.wantTotal)
			}

			for i, wantTitle := range sq.wantTitles {
				if i < len(payload.Items) && payload.Items[i].Title != wantTitle {
					t.Errorf("Items[%d].Title = %q, want %q", i, payload.Items[i].Title, wantTitle)
				}
			}
		})
	}
}
