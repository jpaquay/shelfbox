package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

func safeToolError(toolName string, err error) map[string]any {
	if err != nil {
		log.Printf("voice tool %s failed: %s", toolName, crypto.RedactSecrets(err.Error()))
	}
	return map[string]any{"error": "unable to complete library operation right now"}
}

const (
	maxToolMetaRunes    = 250
	maxToolSummaryRunes = 600
	maxToolArgRunes     = 500
	maxToolIDLen        = 128
)

func sanitizeToolText(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.Join(strings.Fields(b.String()), " ")
	if maxRunes > 0 && utf8.RuneCountInString(cleaned) > maxRunes {
		runes := []rune(cleaned)
		cleaned = strings.TrimSpace(string(runes[:maxRunes])) + "..."
	}
	return cleaned
}

// UIAction represents a UI navigation, filter, modal, or theme update dispatched to the browser.
type UIAction struct {
	Action  string         `json:"action"`
	Payload map[string]any `json:"payload,omitempty"`
}

// ToolDeclarations returns the Gemini Live function declarations for ShelfBox voice navigation and queries.
func ToolDeclarations() []map[string]any {
	return []map[string]any{
		{
			"name":        "navigate_to",
			"description": "Navigate the ShelfBox web UI to a specific page (collection, scan, series, locations, settings) or a specific series detail view.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"page": map[string]any{
						"type":        "STRING",
						"description": "Target page route: collection, scan, series, locations, or settings.",
						"enum":        []string{"collection", "scan", "series", "locations", "settings"},
					},
					"series_id": map[string]any{
						"type":        "STRING",
						"description": "Optional series ID when navigating to page=series.",
					},
				},
				"required": []string{"page"},
			},
		},
		{
			"name":        "search_collection",
			"description": "Search and filter the user's books and comics collection in ShelfBox, updating the UI view and returning matching items.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "STRING",
						"description": "Free-text search query (title, series, author, publisher, or ISBN).",
					},
					"item_type": map[string]any{
						"type":        "STRING",
						"description": "Filter by item type.",
						"enum":        []string{"book", "comic", "manga", "graphic_novel", "magazine"},
					},
					"reading_status": map[string]any{
						"type":        "STRING",
						"description": "Filter by reading status.",
						"enum":        []string{"unread", "reading", "read", "abandoned", "wishlist"},
					},
					"loaned": map[string]any{
						"type":        "BOOLEAN",
						"description": "True to show only items currently loaned out.",
					},
					"cover_status": map[string]any{
						"type":        "STRING",
						"description": "Filter by cover presence.",
						"enum":        []string{"with_cover", "missing_cover"},
					},
					"location_name": map[string]any{
						"type":        "STRING",
						"description": "Filter by room, bookcase, or shelf name (partial match).",
					},
					"sort": map[string]any{
						"type":        "STRING",
						"description": "Sort order for results.",
						"enum":        []string{"updated_desc", "series_asc", "title_asc", "year_desc"},
					},
				},
			},
		},
		{
			"name":        "open_item",
			"description": "Open the detail sheet for a specific book or comic by ID or title query.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"item_id": map[string]any{
						"type":        "STRING",
						"description": "Exact item ID if already known.",
					},
					"title_query": map[string]any{
						"type":        "STRING",
						"description": "Title, series, or author query to find and open the best matching book.",
					},
				},
			},
		},
		{
			"name":        "get_library_stats",
			"description": "Get summary counts of the user's library (total items, books, comics, series, locations, loaned items, wishlist, missing covers).",
			"parameters": map[string]any{
				"type":       "OBJECT",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "get_series_gaps",
			"description": "Inspect comic or book series and report missing volume numbers or open a series page.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"series_name": map[string]any{
						"type":        "STRING",
						"description": "Optional series name filter. Omit to list top series with missing volumes.",
					},
				},
			},
		},
		{
			"name":        "list_locations",
			"description": "List all shelf locations, bookcases, and rooms with their item counts.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"navigate": map[string]any{
						"type":        "BOOLEAN",
						"description": "Whether to also navigate the UI to the Locations page.",
					},
				},
			},
		},
		{
			"name":        "set_theme",
			"description": "Switch ShelfBox UI between light mode and dark mode.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"theme": map[string]any{
						"type": "STRING",
						"enum": []string{"light", "dark", "toggle"},
					},
				},
				"required": []string{"theme"},
			},
		},
		{
			"name":        "open_quick_add",
			"description": "Open the Add Book / ISBN modal pre-filled with optional book details.",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"title":       map[string]any{"type": "STRING"},
					"isbn":        map[string]any{"type": "STRING"},
					"series_name": map[string]any{"type": "STRING"},
					"item_type": map[string]any{
						"type": "STRING",
						"enum": []string{"book", "comic", "manga", "graphic_novel", "magazine"},
					},
				},
			},
		},
		{
			"name":        "update_reading_status",
			"description": "Update the reading status of a book or comic (e.g., mark as read, reading, unread, abandoned, or wishlist).",
			"parameters": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"item_id": map[string]any{
						"type":        "STRING",
						"description": "Item ID if known.",
					},
					"title_query": map[string]any{
						"type":        "STRING",
						"description": "Title or series search query if item_id is not known.",
					},
					"reading_status": map[string]any{
						"type": "STRING",
						"enum": []string{"unread", "reading", "read", "abandoned", "wishlist"},
					},
				},
				"required": []string{"reading_status"},
			},
		},
	}
}

// ExecuteTool runs a declared ShelfBox voice tool against store (scoped to ctx's tenant)
// and returns the JSON-serializable tool result plus an optional UIAction for the browser.
func ExecuteTool(ctx context.Context, store db.Store, name string, args map[string]any) (map[string]any, *UIAction) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return map[string]any{"error": "request canceled"}, nil
	}
	if store == nil {
		return map[string]any{"error": "store unavailable"}, nil
	}

	switch name {
	case "navigate_to":
		page := normalizeNavigatePage(strArg(args, "page"))
		seriesID := truncateRunes(strArg(args, "series_id"), maxToolIDLen)
		if seriesID == "." || seriesID == ".." {
			seriesID = ""
		}
		hash := "#/" + page
		if page == "series" && seriesID != "" {
			hash = "#/series/" + url.PathEscape(seriesID)
		}
		return map[string]any{"ok": true, "navigated_to": hash}, &UIAction{
			Action:  "navigate",
			Payload: map[string]any{"hash": hash, "page": page, "series_id": seriesID},
		}

	case "search_collection":
		filter := db.ItemFilter{
			Query:         strArg(args, "query"),
			ItemType:      strArg(args, "item_type"),
			ReadingStatus: strArg(args, "reading_status"),
			CoverStatus:   strArg(args, "cover_status"),
			Sort:          strArg(args, "sort"),
			Limit:         10,
		}
		if b, ok := boolArg(args, "loaned"); ok {
			filter.Loaned = &b
		}
		var resolvedLocationName string
		if locName := strArg(args, "location_name"); locName != "" {
			lower := foldLatin(locName)
			if lower == "" {
				return map[string]any{
					"total":             0,
					"returned":          0,
					"resolved_location": "",
					"items":             []map[string]any{},
					"message":           fmt.Sprintf("No location matching %q found.", sanitizeToolText(locName, 80)),
				}, nil
			}
			locs, err := store.ListLocations(ctx)
			if err != nil {
				return safeToolError(name, err), nil
			}
			var exactMatches, partialMatches []db.Location
			for _, l := range locs {
				if foldLatin(l.Name) == lower || foldLatin(l.Path) == lower {
					exactMatches = append(exactMatches, l)
				} else if strings.Contains(foldLatin(l.Path), lower) || strings.Contains(foldLatin(l.Name), lower) {
					partialMatches = append(partialMatches, l)
				}
			}
			switch {
			case len(exactMatches) == 1:
				filter.LocationID = exactMatches[0].ID
				resolvedLocationName = exactMatches[0].Path
			case len(exactMatches) > 1:
				return map[string]any{
					"ambiguous":           true,
					"message":             "Multiple matching locations found. Ask the user to clarify which location they mean.",
					"location_candidates": locationCandidates(exactMatches),
				}, nil
			case len(partialMatches) == 1:
				filter.LocationID = partialMatches[0].ID
				resolvedLocationName = partialMatches[0].Path
			case len(partialMatches) > 1:
				return map[string]any{
					"ambiguous":           true,
					"message":             "Multiple matching locations found. Ask the user to clarify which location they mean.",
					"location_candidates": locationCandidates(partialMatches),
				}, nil
			default:
				return map[string]any{
					"total":             0,
					"returned":          0,
					"resolved_location": "",
					"items":             []map[string]any{},
					"message":           fmt.Sprintf("No location matching %q found.", sanitizeToolText(locName, 80)),
				}, nil
			}
		}
		items, total, err := store.ListItems(ctx, filter)
		if err != nil {
			return safeToolError(name, err), nil
		}
		summaries := make([]map[string]any, 0, len(items))
		for _, it := range items {
			summaries = append(summaries, map[string]any{
				"id":             it.ID,
				"title":          sanitizeToolText(it.Title, maxToolMetaRunes),
				"series_name":    sanitizeToolText(it.SeriesName, maxToolMetaRunes),
				"volume_number":  sanitizeToolText(it.VolumeNumber, 40),
				"authors":        sanitizeToolText(it.Authors, maxToolMetaRunes),
				"item_type":      it.ItemType,
				"reading_status": it.ReadingStatus,
				"location":       sanitizeToolText(it.LocationPath, maxToolMetaRunes),
				"loaned_to":      sanitizeToolText(it.LoanedTo, maxToolMetaRunes),
			})
		}
		uiFilter := map[string]any{
			"q":              filter.Query,
			"location_id":    filter.LocationID,
			"item_type":      filter.ItemType,
			"reading_status": filter.ReadingStatus,
			"cover_status":   filter.CoverStatus,
			"sort":           filter.Sort,
		}
		if filter.Loaned != nil {
			if *filter.Loaned {
				uiFilter["loaned"] = "true"
			} else {
				uiFilter["loaned"] = "false"
			}
		}
		return map[string]any{
				"total":             total,
				"returned":          len(summaries),
				"resolved_location": resolvedLocationName,
				"items":             summaries,
			}, &UIAction{
				Action:  "filter_collection",
				Payload: uiFilter,
			}

	case "open_item":
		itemID := strArg(args, "item_id")
		if len(itemID) > maxToolIDLen {
			return map[string]any{"found": false, "message": "Invalid item_id."}, nil
		}
		var item *db.Item
		if itemID != "" {
			if it, err := store.GetItem(ctx, itemID); err == nil {
				item = it
			} else if ctx.Err() != nil {
				return map[string]any{"error": "request canceled"}, nil
			}
		}
		if item == nil {
			q := strArg(args, "title_query")
			if q == "" {
				if itemID != "" {
					return map[string]any{"found": false, "message": fmt.Sprintf("No item found with id %q.", sanitizeToolText(itemID, maxToolIDLen))}, nil
				}
				return map[string]any{"error": "item_id or title_query is required"}, nil
			}
			items, total, err := store.ListItems(ctx, db.ItemFilter{Query: q, Limit: 5})
			if err != nil {
				return safeToolError(name, err), nil
			}
			if len(items) == 0 {
				return map[string]any{"found": false, "message": "No matching book or comic found."}, nil
			}
			if len(items) > 1 {
				if exact := uniqueExactTitleMatch(items, q); exact != nil {
					item = exact
				} else {
					return map[string]any{
						"found":         false,
						"ambiguous":     true,
						"total_matches": total,
						"message":       "Multiple matching books found. Ask the user to clarify which book to open, then call open_item with its item_id.",
						"candidates":    itemCandidates(items),
					}, nil
				}
			} else {
				item = &items[0]
			}
		}
		return map[string]any{
				"found":          true,
				"id":             item.ID,
				"title":          sanitizeToolText(item.Title, maxToolMetaRunes),
				"series_name":    sanitizeToolText(item.SeriesName, maxToolMetaRunes),
				"volume_number":  sanitizeToolText(item.VolumeNumber, 40),
				"authors":        sanitizeToolText(item.Authors, maxToolMetaRunes),
				"publisher":      sanitizeToolText(item.Publisher, maxToolMetaRunes),
				"location":       sanitizeToolText(item.LocationPath, maxToolMetaRunes),
				"reading_status": item.ReadingStatus,
				"loaned_to":      sanitizeToolText(item.LoanedTo, maxToolMetaRunes),
				"summary":        sanitizeToolText(item.Summary, maxToolSummaryRunes),
			}, &UIAction{
				Action:  "open_item",
				Payload: map[string]any{"item_id": item.ID},
			}

	case "get_library_stats":
		st, err := store.GetStats(ctx)
		if err != nil {
			return safeToolError(name, err), nil
		}
		return map[string]any{
			"total_items":       st.TotalItems,
			"books_count":       st.BooksCount,
			"comics_count":      st.ComicsCount,
			"series_count":      st.SeriesCount,
			"locations_count":   st.LocationsCount,
			"loaned_count":      st.LoanedCount,
			"wishlist_count":    st.WishlistCount,
			"missing_covers":    st.MissingCovers,
			"missing_summaries": st.MissingSummaries,
			"pending_scans":     st.PendingScans,
		}, nil

	case "get_series_gaps":
		rawQ := strArg(args, "series_name")
		q := foldLatin(rawQ)
		if rawQ != "" && q == "" {
			return map[string]any{
				"count":  0,
				"series": []map[string]any{},
			}, nil
		}
		allSeries, err := store.ListSeries(ctx)
		if err != nil {
			return safeToolError(name, err), nil
		}
		var matches []map[string]any
		var exactSeriesIDs []string
		var firstSeriesID string
		for _, sr := range allSeries {
			if sr.OwnedCount == 0 && sr.WishlistCount == 0 {
				continue
			}
			if q != "" {
				srFold := foldLatin(sr.Name)
				if !strings.Contains(srFold, q) {
					continue
				}
				if firstSeriesID == "" {
					firstSeriesID = sr.ID
				}
				if srFold == q {
					exactSeriesIDs = append(exactSeriesIDs, sr.ID)
				}
			} else if len(sr.MissingVolumes) == 0 {
				continue
			}
			matches = append(matches, map[string]any{
				"id":              sr.ID,
				"name":            sanitizeToolText(sr.Name, maxToolMetaRunes),
				"owned_count":     sr.OwnedCount,
				"missing_volumes": sr.MissingVolumes,
				"max_volume":      sr.MaxVolume,
				"expected_total":  sr.ExpectedTotal,
			})
			if len(matches) >= 10 {
				break
			}
		}
		var ui *UIAction
		if q != "" {
			var navSeriesID string
			if len(matches) == 1 {
				navSeriesID = firstSeriesID
			} else if len(matches) > 1 && len(exactSeriesIDs) == 1 {
				navSeriesID = exactSeriesIDs[0]
			}
			if navSeriesID != "" && navSeriesID != "." && navSeriesID != ".." {
				ui = &UIAction{
					Action:  "navigate",
					Payload: map[string]any{"hash": "#/series/" + url.PathEscape(navSeriesID), "page": "series", "series_id": navSeriesID},
				}
			} else if len(matches) > 1 {
				return map[string]any{
					"count":     len(matches),
					"ambiguous": true,
					"message":   "Multiple matching series found. Ask the user to clarify which series they mean, then navigate with its series_id.",
					"series":    matches,
				}, nil
			}
		} else {
			ui = &UIAction{
				Action:  "navigate",
				Payload: map[string]any{"hash": "#/series", "page": "series"},
			}
		}
		return map[string]any{
			"count":  len(matches),
			"series": matches,
		}, ui

	case "list_locations":
		locs, err := store.ListLocations(ctx)
		if err != nil {
			return safeToolError(name, err), nil
		}
		out := make([]map[string]any, 0, len(locs))
		for _, l := range locs {
			out = append(out, map[string]any{
				"id":          l.ID,
				"name":        sanitizeToolText(l.Name, maxToolMetaRunes),
				"path":        sanitizeToolText(l.Path, maxToolMetaRunes),
				"total_count": l.TotalCount,
			})
		}
		var ui *UIAction
		if nav, ok := boolArg(args, "navigate"); ok && nav {
			ui = &UIAction{
				Action:  "navigate",
				Payload: map[string]any{"hash": "#/locations", "page": "locations"},
			}
		}
		return map[string]any{"count": len(out), "locations": out}, ui

	case "set_theme":
		theme := strings.ToLower(strArg(args, "theme"))
		if theme != "light" && theme != "dark" && theme != "toggle" {
			theme = "toggle"
		}
		return map[string]any{"ok": true, "theme": theme}, &UIAction{
			Action:  "set_theme",
			Payload: map[string]any{"theme": theme},
		}

	case "open_quick_add":
		defaults := map[string]any{}
		for _, k := range []string{"title", "isbn", "series_name", "item_type"} {
			if v := sanitizeToolText(strArg(args, k), maxToolMetaRunes); v != "" {
				defaults[k] = v
			}
		}
		return map[string]any{"ok": true, "opened": true}, &UIAction{
			Action:  "open_quick_add",
			Payload: defaults,
		}

	case "update_reading_status":
		status := strings.ToLower(strArg(args, "reading_status"))
		if !isValidReadingStatus(status) {
			return map[string]any{"error": "valid reading_status (unread, reading, read, abandoned, wishlist) is required"}, nil
		}
		itemID := strArg(args, "item_id")
		if len(itemID) > maxToolIDLen {
			return map[string]any{"updated": false, "message": "Invalid item_id."}, nil
		}
		var item *db.Item
		if itemID != "" {
			if it, err := store.GetItem(ctx, itemID); err == nil {
				item = it
			} else if ctx.Err() != nil {
				return map[string]any{"error": "request canceled"}, nil
			}
		}
		if item == nil {
			q := strArg(args, "title_query")
			if q == "" {
				if itemID != "" {
					return map[string]any{"updated": false, "message": fmt.Sprintf("No item found with id %q.", sanitizeToolText(itemID, maxToolIDLen))}, nil
				}
				return map[string]any{"error": "item_id or title_query is required"}, nil
			}
			items, total, err := store.ListItems(ctx, db.ItemFilter{Query: q, Limit: 5})
			if err != nil {
				return safeToolError(name, err), nil
			}
			if len(items) == 0 {
				return map[string]any{"updated": false, "message": "No matching book found."}, nil
			}
			if len(items) > 1 {
				if exact := uniqueExactTitleMatch(items, q); exact != nil {
					item = exact
				} else {
					return map[string]any{
						"updated":       false,
						"ambiguous":     true,
						"total_matches": total,
						"message":       "Multiple matching books found. Ask the user to clarify which book to update, then call update_reading_status with its item_id.",
						"candidates":    itemCandidates(items),
					}, nil
				}
			} else {
				item = &items[0]
			}
		}
		labelIDs := make([]string, 0, len(item.Labels))
		for _, lb := range item.Labels {
			labelIDs = append(labelIDs, lb.ID)
		}
		updated, err := store.UpdateItem(ctx, item.ID, db.ItemInput{
			Title:          item.Title,
			Subtitle:       item.Subtitle,
			ItemType:       item.ItemType,
			SeriesName:     item.SeriesName,
			VolumeNumber:   item.VolumeNumber,
			Authors:        item.Authors,
			Illustrators:   item.Illustrators,
			Publisher:      item.Publisher,
			PublishedYear:  item.PublishedYear,
			ISBN10:         item.ISBN10,
			ISBN13:         item.ISBN13,
			Language:       item.Language,
			PageCount:      item.PageCount,
			Summary:        item.Summary,
			Notes:          item.Notes,
			LocationID:     item.LocationID,
			ReadingStatus:  status,
			Rating:         item.Rating,
			LoanedTo:       item.LoanedTo,
			LoanedAt:       item.LoanedAt,
			LoanDueAt:      item.LoanDueAt,
			CoverSourceURL: item.CoverSourceURL,
			EnrichStatus:   item.EnrichStatus,
			LabelIDs:       labelIDs,
		})
		if err != nil {
			return safeToolError(name, err), nil
		}
		if updated == nil {
			return map[string]any{"updated": false, "message": "Unable to update book."}, nil
		}
		return map[string]any{
				"updated":        true,
				"id":             updated.ID,
				"title":          sanitizeToolText(updated.Title, maxToolMetaRunes),
				"reading_status": updated.ReadingStatus,
			}, &UIAction{
				Action:  "refresh",
				Payload: map[string]any{"item_id": updated.ID},
			}

	default:
		return map[string]any{"error": fmt.Sprintf("unknown tool %q", name)}, nil
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

func strArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	var raw string
	switch t := v.(type) {
	case string:
		raw = t
	default:
		b, _ := json.Marshal(t)
		raw = strings.Trim(string(b), `"`)
	}
	raw = strings.ToValidUTF8(strings.TrimSpace(raw), "")
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	count := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if count >= maxToolArgRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func boolArg(args map[string]any, key string) (bool, bool) {
	if args == nil {
		return false, false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return false, false
	}
	if b, ok := v.(bool); ok {
		return b, true
	}
	return false, false
}

func normalizeNavigatePage(page string) string {
	switch strings.ToLower(strings.TrimSpace(page)) {
	case "collection", "scan", "series", "locations", "settings":
		return strings.ToLower(strings.TrimSpace(page))
	default:
		return "collection"
	}
}

func isValidReadingStatus(status string) bool {
	switch status {
	case "unread", "reading", "read", "abandoned", "wishlist":
		return true
	default:
		return false
	}
}

func uniqueExactTitleMatch(items []db.Item, query string) *db.Item {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	var match *db.Item
	for i := range items {
		if strings.EqualFold(strings.TrimSpace(items[i].Title), q) {
			if match != nil {
				return nil
			}
			match = &items[i]
		}
	}
	return match
}

func itemCandidates(items []db.Item) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"id":             it.ID,
			"title":          sanitizeToolText(it.Title, maxToolMetaRunes),
			"series_name":    sanitizeToolText(it.SeriesName, maxToolMetaRunes),
			"volume_number":  sanitizeToolText(it.VolumeNumber, 40),
			"authors":        sanitizeToolText(it.Authors, maxToolMetaRunes),
			"reading_status": it.ReadingStatus,
		})
	}
	return out
}

func foldLatin(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case 'à', 'á', 'â', 'ã', 'ä', 'å':
			b.WriteByte('a')
		case 'æ':
			b.WriteString("ae")
		case 'ç':
			b.WriteByte('c')
		case 'è', 'é', 'ê', 'ë':
			b.WriteByte('e')
		case 'ì', 'í', 'î', 'ï':
			b.WriteByte('i')
		case 'ñ':
			b.WriteByte('n')
		case 'ò', 'ó', 'ô', 'õ', 'ö', 'ø':
			b.WriteByte('o')
		case 'œ':
			b.WriteString("oe")
		case 'ù', 'ú', 'û', 'ü':
			b.WriteByte('u')
		case 'ý', 'ÿ':
			b.WriteByte('y')
		case 'ß':
			b.WriteString("ss")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func locationCandidates(locs []db.Location) []map[string]any {
	limit := len(locs)
	if limit > 10 {
		limit = 10
	}
	out := make([]map[string]any, 0, limit)
	for _, l := range locs[:limit] {
		out = append(out, map[string]any{
			"id":          l.ID,
			"name":        sanitizeToolText(l.Name, maxToolMetaRunes),
			"path":        sanitizeToolText(l.Path, maxToolMetaRunes),
			"total_count": l.TotalCount,
		})
	}
	return out
}
