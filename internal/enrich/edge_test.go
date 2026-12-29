package enrich

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEnrichmentClientsEdgeCases_ErrorsAndMalformed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "server error"}`))
	}))
	defer srv.Close()

	client := srv.Client()
	ctx := context.Background()

	gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := gb.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected error on HTTP 500")
	}

	ol := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := ol.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected error on HTTP 500")
	}

	ab := &AppleBooksClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := ab.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected error on HTTP 500")
	}

	wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: client}
	if _, err := wiki.openSearch(ctx, srv.URL, "Test"); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
	if _, err := wiki.fetchSummary(ctx, srv.URL, "Test"); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
}

func TestEnrichmentClientsEdgeCases_MalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{malformed json`))
	}))
	defer srv.Close()

	client := srv.Client()
	ctx := context.Background()

	gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := gb.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected decode error on malformed JSON")
	}

	ol := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := ol.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected decode error on malformed JSON")
	}

	ab := &AppleBooksClient{BaseURL: srv.URL, HTTPClient: client}
	if _, err := ab.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
		t.Fatal("expected decode error on malformed JSON")
	}

	wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: client}
	if _, err := wiki.openSearch(ctx, srv.URL, "Test"); err == nil {
		t.Fatal("expected decode error on malformed JSON")
	}
	if _, err := wiki.fetchSummary(ctx, srv.URL, "Test"); err == nil {
		t.Fatal("expected decode error on malformed JSON")
	}
}
