package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
)

const (
	maxConcurrentScansPerUser = 1
	maxConcurrentScansGlobal  = 2
	maxRecentScans            = 5000
	maxBatchCandidateIDs      = 500
	maxScanMultipartInMem     = 4 << 20
	defaultSSEMaxDuration     = 300 * time.Second
)

type scanConcurrencyTracker struct {
	mu     sync.Mutex
	total  int
	byUser map[string]int
}

func getScanTracker(s *Server) *scanConcurrencyTracker {
	return &s.scanTracker
}

func (s *Server) scanConfirmLock(uid, sessionID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sessionID))
	return &s.scanConfirmStripes[h.Sum32()%uint32(len(s.scanConfirmStripes))]
}

func acquireScanSlot(s *Server, uid string) (release func(), httpStatus int, code, msg string) {
	tr := getScanTracker(s)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.byUser == nil {
		tr.byUser = make(map[string]int)
	}
	if tr.byUser[uid] >= maxConcurrentScansPerUser {
		return nil, http.StatusTooManyRequests, "TOO_MANY_CONCURRENT_SCANS", "A bookshelf scan is already in progress for your account. Please wait for it to finish."
	}
	if tr.total >= maxConcurrentScansGlobal {
		return nil, http.StatusServiceUnavailable, "SERVER_BUSY", "Scan pipeline is busy. Please try again in a few seconds."
	}
	tr.total++
	tr.byUser[uid]++
	var once sync.Once
	return func() {
		once.Do(func() {
			tr.mu.Lock()
			if tr.total > 0 {
				tr.total--
			}
			if n := tr.byUser[uid]; n <= 1 {
				delete(tr.byUser, uid)
			} else {
				tr.byUser[uid] = n - 1
			}
			tr.mu.Unlock()
		})
	}, 0, "", ""
}
func (s *Server) handleListScans(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.Store.ListScanSessions(r.Context(), 25)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scans": sessions})
}

func (s *Server) handleCreateScan(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid upload")
		return
	}
	maxBytes := s.Cfg.MaxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+1024*1024)
	parseMem := maxBytes
	if parseMem > maxScanMultipartInMem {
		parseMem = maxScanMultipartInMem
	}
	if err := r.ParseMultipartForm(parseMem); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds %dMB limit", s.Cfg.MaxUploadMB))
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid upload or exceeds %dMB limit", s.Cfg.MaxUploadMB))
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	file, _, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing image form field")
		return
	}
	defer file.Close()

	imageBytes, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(imageBytes) == 0 || int64(len(imageBytes)) > maxBytes {
		writeError(w, http.StatusBadRequest, "image empty or exceeds size limit")
		return
	}

	mimeType := http.DetectContentType(imageBytes)
	ext := imageExtForMime(mimeType)
	if ext == "" {
		writeError(w, http.StatusBadRequest, "unsupported image format: "+mimeType)
		return
	}

	locationID := strings.TrimSpace(r.FormValue("location_id"))
	if locationID != "" && !isValidResourceID(locationID) {
		writeError(w, http.StatusBadRequest, "invalid location_id")
		return
	}
	scanMode := strings.TrimSpace(r.FormValue("scan_mode"))
	if scanMode == "" {
		scanMode = s.Cfg.EffectiveDefaultScanMode()
	}
	if scanMode != vision.ScanModeFullShelf && scanMode != vision.ScanModeSingleShelf {
		writeError(w, http.StatusBadRequest, "invalid scan_mode")
		return
	}
	wantsStream := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") ||
		strings.TrimSpace(r.FormValue("stream")) == "1"
	cfg, _, bErr := vision.ValidateImageBounds(imageBytes, vision.MaxVisionImageDim, vision.MaxVisionImagePixels)
	if bErr != nil {
		if errors.Is(bErr, vision.ErrImageTooLarge) {
			writeCodeError(w, http.StatusBadRequest, "IMAGE_TOO_LARGE", "image dimensions exceed allowed limits")
		} else {
			log.Printf("scan image validation failed: %v", bErr)
			writeCodeError(w, http.StatusBadRequest, "INVALID_IMAGE", "invalid image file")
		}
		return
	}
	width, _ := strconv.Atoi(r.FormValue("width"))
	height, _ := strconv.Atoi(r.FormValue("height"))
	if width <= 0 || height <= 0 || width > vision.MaxVisionImageDim || height > vision.MaxVisionImageDim {
		width = cfg.Width
		height = cfg.Height
	}

	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	imgSum := sha256.Sum256(imageBytes)
	scanDedupKey := uid + ":" + hex.EncodeToString(imgSum[:]) + ":" + scanMode
	if existingSessID := s.lookupRecentScan(scanDedupKey); existingSessID != "" {
		if existingSess, gErr := s.Store.GetScanSession(r.Context(), existingSessID); gErr == nil && existingSess.Status != "failed" {
			writeJSON(w, http.StatusOK, existingSess)
			return
		}
	}

	if s.Vision == nil {
		writeError(w, http.StatusServiceUnavailable, "vision analyzer unavailable")
		return
	}
	if s.Blobs == nil {
		writeError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}
	if s.ScanLimiter != nil && !s.ScanLimiter.Allow("scan:"+uid) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many bookshelf scan requests. Please wait before scanning again.")
		return
	}
	releaseScanSlot, slotStatus, slotCode, slotMsg := acquireScanSlot(s, uid)
	if slotStatus != 0 {
		if slotStatus == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "5")
		}
		writeCodeError(w, slotStatus, slotCode, slotMsg)
		return
	}
	defer releaseScanSlot()
	apiKey, keySource, commitUsage, releaseUsage, block := s.checkAndReserveAICall(r.Context(), r, "scan")
	if block != nil {
		writeCodeError(w, block.HTTPStatus, block.Code, block.Message)
		return
	}
	defer releaseUsage()
	_, _, visionModel, _, _ := s.resolveGeminiConfig(r.Context())

	sess, err := s.Store.CreateScanSession(r.Context(), "", mimeType, width, height, locationID, visionModel)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	filename := sess.ID + ext
	if err := s.Blobs.Put(r.Context(), blob.KindScans, filename, imageBytes, mimeType); err != nil {
		log.Printf("scan blob put failed for session %s: %v", sess.ID, crypto.RedactSecrets(err.Error()))
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_, _ = s.Store.DeleteScanSession(cleanupCtx, sess.ID)
		cancelCleanup()
		writeError(w, http.StatusInternalServerError, "failed to store scan image")
		return
	}

	// Update stored image filename
	if err := s.Store.SetScanImagePath(r.Context(), sess.ID, filename); err != nil {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_ = s.Blobs.Delete(cleanupCtx, blob.KindScans, filename)
		_, _ = s.Store.DeleteScanSession(cleanupCtx, sess.ID)
		cancelCleanup()
		writeStoreError(w, err)
		return
	}

	scanDeadline := time.Duration(s.Cfg.EffectiveHTTPWriteTimeoutSec()) * time.Second
	if scanDeadline < defaultSSEMaxDuration {
		scanDeadline = defaultSSEMaxDuration
	}
	scanCtx, cancelScan := context.WithTimeout(r.Context(), scanDeadline)
	defer cancelScan()

	var (
		sseMu     sync.Mutex
		stopAlive chan struct{}
		aliveDone chan struct{}
		rc        *http.ResponseController
	)
	writeSSE := func(event string, payload any) {
		if !wantsStream {
			return
		}
		raw, mErr := json.Marshal(payload)
		if mErr != nil {
			return
		}
		sseMu.Lock()
		defer sseMu.Unlock()
		if _, wErr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); wErr != nil {
			cancelScan()
			return
		}
		if rc != nil {
			if fErr := rc.Flush(); fErr != nil {
				cancelScan()
			}
		}
	}
	stopKeepalive := func() {
		if stopAlive != nil {
			close(stopAlive)
			<-aliveDone
			stopAlive = nil
		}
	}
	if wantsStream {
		rc = http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Time{})
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if fErr := rc.Flush(); fErr != nil {
			cancelScan()
		}

		stopAlive = make(chan struct{})
		aliveDone = make(chan struct{})
		keepaliveEvery := time.Duration(s.Cfg.EffectiveScanStreamKeepaliveSec()) * time.Second
		go func() {
			defer close(aliveDone)
			tk := time.NewTicker(keepaliveEvery)
			defer tk.Stop()
			for {
				select {
				case <-stopAlive:
					return
				case <-scanCtx.Done():
					return
				case <-tk.C:
					sseMu.Lock()
					_, wErr := fmt.Fprint(w, ": keepalive\n\n")
					var fErr error
					if wErr == nil && rc != nil {
						fErr = rc.Flush()
					}
					sseMu.Unlock()
					if wErr != nil || fErr != nil {
						cancelScan()
						return
					}
				}
			}
		}()
		defer stopKeepalive()
	}

	type scanProgressEvent struct {
		SessionID string `json:"session_id"`
		vision.ScanProgress
	}
	emitProgress := func(p vision.ScanProgress) {
		if strings.TrimSpace(p.ScanMode) == "" {
			p.ScanMode = scanMode
		}
		if strings.TrimSpace(p.Resolution) == "" {
			p.Resolution = s.Cfg.EffectiveVisionResolution(p.ScanMode)
		}
		if strings.TrimSpace(p.UpdatedAt) == "" {
			p.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		}
		if rawProg, mErr := json.Marshal(p); mErr == nil {
			_ = s.Store.SetScanProgress(scanCtx, sess.ID, string(rawProg))
		}
		writeSSE("progress", scanProgressEvent{
			SessionID:    sess.ID,
			ScanProgress: p,
		})
	}
	emitProgress(vision.ScanProgress{
		Stage:      "preparing",
		ScanMode:   scanMode,
		Resolution: s.Cfg.EffectiveVisionResolution(scanMode),
	})

	respondScanErr := func(httpStatus int, code, msg string) {
		redacted := crypto.RedactSecrets(msg)
		if wantsStream {
			stopKeepalive()
			writeSSE("error", map[string]any{
				"error":      redacted,
				"code":       code,
				"status":     httpStatus,
				"session_id": sess.ID,
			})
			return
		}
		if code != "" {
			writeCodeError(w, httpStatus, code, msg)
			return
		}
		writeError(w, httpStatus, msg)
	}

	// Commit starter/daily quota once pre-flight validation, blob persistence, and concurrency
	// checks pass and upstream Gemini AI calls are dispatched so mid-stream aborts still count.
	if scanCtx.Err() != nil {
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_, _ = s.Store.SaveScanResults(persistCtx, sess.ID, "failed", "request canceled before analysis", nil)
		cancelPersist()
		respondScanErr(http.StatusServiceUnavailable, "REQUEST_CANCELED", "scan canceled before analysis")
		return
	}
	commitUsage()

	var detected []vision.DetectedBook
	var triage *vision.ScanTriage
	if progAnalyzer, ok := s.Vision.(vision.ProgressAnalyzer); ok {
		scanRes, analyzeErr := progAnalyzer.AnalyzeBookshelfWithProgress(scanCtx, imageBytes, mimeType, apiKey, visionModel, scanMode, emitProgress)
		err = analyzeErr
		if scanRes != nil {
			detected = scanRes.Books
			triage = scanRes.Triage
		}
	} else if detailed, ok := s.Vision.(vision.DetailedAnalyzer); ok {
		emitProgress(vision.ScanProgress{
			Stage:       "reading",
			ScanMode:    scanMode,
			Resolution:  s.Cfg.EffectiveVisionResolution(scanMode),
			ReaderModel: visionModel,
		})
		scanRes, analyzeErr := detailed.AnalyzeBookshelfDetailed(scanCtx, imageBytes, mimeType, apiKey, visionModel, scanMode)
		err = analyzeErr
		if scanRes != nil {
			detected = scanRes.Books
			triage = scanRes.Triage
		}
	} else {
		emitProgress(vision.ScanProgress{
			Stage:       "reading",
			ScanMode:    scanMode,
			Resolution:  s.Cfg.EffectiveVisionResolution(scanMode),
			ReaderModel: visionModel,
		})
		detected, err = s.Vision.AnalyzeBookshelf(scanCtx, imageBytes, mimeType, apiKey, visionModel, scanMode)
	}
	imageBytes = nil
	if triage != nil {
		if rawTriage, mErr := json.Marshal(triage); mErr == nil {
			_ = s.Store.SetScanTriage(scanCtx, sess.ID, string(rawTriage))
		}
	}
	if err != nil {
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancelPersist()
		if rawProg, mErr := json.Marshal(vision.ScanProgress{
			Stage:       "failed",
			ScanMode:    scanMode,
			Resolution:  s.Cfg.EffectiveVisionResolution(scanMode),
			ReaderModel: visionModel,
			UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
		}); mErr == nil {
			_ = s.Store.SetScanProgress(persistCtx, sess.ID, string(rawProg))
		}
		_, _ = s.Store.SaveScanResults(persistCtx, sess.ID, "failed", crypto.RedactSecrets(err.Error()), nil)
		if s.markUserKeyInvalidIfMatching(persistCtx, keySource, apiKey, err) {
			respondScanErr(http.StatusPreconditionRequired, "USER_KEY_INVALID", "Your saved Gemini API key was rejected by Google. Update or remove it in Settings.")
			return
		}
		if errors.Is(err, vision.ErrMissingAPIKey) {
			respondScanErr(http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED", "GEMINI_API_KEY is not configured. Connect your free AI Studio key in Settings to scan bookshelf photos.")
			return
		}
		if errors.Is(err, vision.ErrNoBooksDetected) {
			respondScanErr(http.StatusUnprocessableEntity, "NO_BOOKS_DETECTED", "No books or comic spines detected in this photo. Please take a clearer shot of your shelves.")
			return
		}
		log.Printf("scan analysis failed for session %s: %v", sess.ID, crypto.RedactSecrets(err.Error()))
		respondScanErr(http.StatusBadGateway, "", "bookshelf scan analysis failed")
		return
	}
	emitProgress(vision.ScanProgress{
		Stage:         "saving",
		ScanMode:      scanMode,
		Resolution:    s.Cfg.EffectiveVisionResolution(scanMode),
		ReaderModel:   visionModel,
		DetectedSoFar: len(detected),
	})

	cands := make([]db.ScanCandidateInput, 0, len(detected))
	for i, d := range detected {
		box := clampBox2D(d.Box2D)
		cands = append(cands, db.ScanCandidateInput{
			Position:     i + 1,
			BoxYMin:      box[0],
			BoxXMin:      box[1],
			BoxYMax:      box[2],
			BoxXMax:      box[3],
			RawSpineText: d.RawSpineText,
			Title:        d.Title,
			Subtitle:     d.Subtitle,
			SeriesName:   d.SeriesName,
			VolumeNumber: d.VolumeNumber,
			Authors:      d.Authors,
			Illustrators: d.Illustrators,
			Publisher:    d.Publisher,
			ItemType:     d.ItemType,
			Language:     d.Language,
			ISBN:         d.ISBN,
			Confidence:   d.Confidence,
		})
	}

	updated, err := s.Store.SaveScanResults(r.Context(), sess.ID, "reviewing", "", cands)
	if err != nil {
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_, _ = s.Store.SaveScanResults(persistCtx, sess.ID, "failed", crypto.RedactSecrets(err.Error()), nil)
		cancelPersist()
		log.Printf("save scan results failed for session %s: %v", sess.ID, crypto.RedactSecrets(err.Error()))
		if wantsStream {
			respondScanErr(http.StatusInternalServerError, "", "failed to save scan results")
			return
		}
		writeStoreError(w, err)
		return
	}
	s.recordRecentScan(scanDedupKey, sess.ID)
	if wantsStream {
		stopKeepalive()
		writeSSE("complete", updated)
		return
	}
	writeJSON(w, http.StatusCreated, updated)
}

func (s *Server) handleGetScan(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	sess, err := s.Store.GetScanSession(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleDeleteScan(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	mu := s.scanConfirmLock(uid, id)
	mu.Lock()
	imgPath, err := s.Store.DeleteScanSession(r.Context(), id)
	mu.Unlock()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if imgPath != "" && s.Blobs != nil {
		if base := filepath.Base(imgPath); isSafeBlobFilename(base) {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_ = s.Blobs.Delete(cleanupCtx, blob.KindScans, base)
			cancelCleanup()
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleGetScanImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	sess, err := s.Store.GetScanSession(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if sess.ImagePath == "" || s.Blobs == nil {
		writeError(w, http.StatusNotFound, "scan image not found")
		return
	}
	filename := filepath.Base(sess.ImagePath)
	if !isSafeBlobFilename(filename) {
		writeError(w, http.StatusNotFound, "scan image missing")
		return
	}
	cacheControl := "private, max-age=86400"
	if ss, ok := s.Blobs.(blob.StreamStore); ok {
		meta, err := ss.Stat(r.Context(), blob.KindScans, filename)
		if err != nil {
			writeError(w, http.StatusNotFound, "scan image missing")
			return
		}
		var etag string
		if meta.ETag != "" {
			etag = fmt.Sprintf("\"%s\"", meta.ETag)
			if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
				w.Header().Set("ETag", etag)
				w.Header().Set("Cache-Control", cacheControl)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		rc, rmeta, err := ss.OpenReader(r.Context(), blob.KindScans, filename)
		if err != nil {
			writeError(w, http.StatusNotFound, "scan image missing")
			return
		}
		defer rc.Close()
		ct := rmeta.ContentType
		if ct == "" {
			ct = meta.ContentType
		}
		w.Header().Set("Content-Type", safeServeImageContentType(ct))
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)
		return
	}
	data, ct, err := s.Blobs.Get(r.Context(), blob.KindScans, filename)
	if err != nil {
		writeError(w, http.StatusNotFound, "scan image missing")
		return
	}
	w.Header().Set("Content-Type", safeServeImageContentType(ct))
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleLookupCandidate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	cid := r.PathValue("cid")
	if !isValidResourceID(sid) || !isValidResourceID(cid) {
		writeError(w, http.StatusBadRequest, "invalid scan or candidate id")
		return
	}
	if s.LookupLimiter != nil && !s.LookupLimiter.Allow("lookup:"+rateLimitKeyForRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many lookup requests. Please wait before trying again.")
		return
	}
	cand, err := s.Store.GetScanCandidate(r.Context(), sid, cid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Enrich == nil {
		writeJSON(w, http.StatusOK, map[string]any{"matches": []any{}})
		return
	}
	matches := s.Enrich.SearchMatches(r.Context(), enrich.SearchQuery{
		ISBN:         cand.ISBN,
		Title:        cand.Title,
		SeriesName:   cand.SeriesName,
		VolumeNumber: cand.VolumeNumber,
		Author:       cand.Authors,
		Language:     cand.Language,
	})
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (s *Server) handleConfirmCandidate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	cid := r.PathValue("cid")
	if !isValidResourceID(sid) || !isValidResourceID(cid) {
		writeError(w, http.StatusBadRequest, "invalid scan or candidate id")
		return
	}

	var in db.ItemInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := validateItemInputBounds(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if loc := strings.TrimSpace(in.LocationID); loc != "" && !isValidResourceID(loc) {
		writeError(w, http.StatusBadRequest, "invalid location_id")
		return
	}

	// Serialize per (uid, sessionID) so concurrent confirms/batch-confirms cannot observe
	// an empty ConfirmedItemID and leak duplicate orphan items (leaf lock; released before enrich).
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	var item *db.Item
	err := func() error {
		mu := s.scanConfirmLock(uid, sid)
		mu.Lock()
		defer mu.Unlock()

		sess, gErr := s.Store.GetScanSession(r.Context(), sid)
		if gErr != nil {
			return gErr
		}
		cand, cErr := s.Store.GetScanCandidate(r.Context(), sid, cid)
		if cErr != nil {
			return cErr
		}

		if strings.TrimSpace(in.LocationID) == "" {
			in.LocationID = sess.DefaultLocationID
		}
		in.ScanCandidateID = cand.ID
		if in.Summary != "" && in.CoverSourceURL != "" {
			in.EnrichStatus = "manual"
		} else {
			in.EnrichStatus = "pending"
		}

		createdNew := false
		if cand.ConfirmedItemID != "" {
			item, gErr = s.Store.UpdateItem(r.Context(), cand.ConfirmedItemID, in)
		} else {
			item, gErr = s.Store.CreateItem(r.Context(), in)
			createdNew = gErr == nil
		}
		if gErr != nil {
			return gErr
		}

		if cfErr := s.Store.ConfirmScanCandidate(r.Context(), sid, cid, item.ID, in); cfErr != nil {
			if createdNew {
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				_ = s.Store.DeleteItem(cleanupCtx, item.ID)
				cancelCleanup()
			}
			return cfErr
		}
		return nil
	}()
	if err != nil {
		writeStoreError(w, err)
		return
	}

	// Fetch/cache cover & summary right away if cover URL was picked or missing, otherwise background queue handles it.
	if s.Enrich != nil && (item.CoverPath == "" || item.Summary == "") {
		if in.CoverSourceURL != "" && in.Summary != "" {
			if s.CoverFetchLimiter != nil && !s.CoverFetchLimiter.Allow("coverfetch:"+rateLimitKeyForRequest(r)) {
				s.Enrich.Enqueue(r.Context(), item.ID)
			} else if cp, dlErr := s.Enrich.DownloadAndCacheCover(r.Context(), item.ID, in.CoverSourceURL); dlErr == nil {
				if sErr := s.Store.SetItemCover(r.Context(), item.ID, cp, in.CoverSourceURL); sErr != nil {
					if s.Blobs != nil && cp != "" && !strings.HasPrefix(cp, "shared:") && cp != item.CoverPath {
						if base := filepath.Base(cp); isSafeBlobFilename(base) {
							cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
							_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, base)
							cancelCleanup()
						}
					}
					s.Enrich.Enqueue(r.Context(), item.ID)
				} else if refreshed, err := s.Store.GetItem(r.Context(), item.ID); err == nil {
					item = refreshed
				}
			} else {
				s.Enrich.Enqueue(r.Context(), item.ID)
			}
		} else {
			s.Enrich.Enqueue(r.Context(), item.ID)
		}
	}

	updatedSess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":    item,
		"session": updatedSess,
	})
}

func (s *Server) handleSkipCandidate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	cid := r.PathValue("cid")
	if !isValidResourceID(sid) || !isValidResourceID(cid) {
		writeError(w, http.StatusBadRequest, "invalid scan or candidate id")
		return
	}
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	mu := s.scanConfirmLock(uid, sid)
	mu.Lock()
	err := s.Store.SetScanCandidateStatus(r.Context(), sid, cid, "skipped")
	mu.Unlock()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleReopenCandidate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	cid := r.PathValue("cid")
	if !isValidResourceID(sid) || !isValidResourceID(cid) {
		writeError(w, http.StatusBadRequest, "invalid scan or candidate id")
		return
	}
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	mu := s.scanConfirmLock(uid, sid)
	mu.Lock()
	err := s.Store.SetScanCandidateStatus(r.Context(), sid, cid, "pending")
	mu.Unlock()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleConfirmBatch(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if !isValidResourceID(sid) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}

	var body struct {
		CandidateIDs   []string `json:"candidate_ids"`
		MinConfidence  string   `json:"min_confidence"` // high, medium, all
		LocationID     string   `json:"location_id"`
		LabelIDs       []string `json:"label_ids"`
		SkipDuplicates *bool    `json:"skip_duplicates"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if len(body.CandidateIDs) > maxBatchCandidateIDs {
		writeError(w, http.StatusBadRequest, "too many candidate_ids")
		return
	}
	if len(body.LabelIDs) > maxItemLabels {
		writeError(w, http.StatusBadRequest, "too many label_ids")
		return
	}
	for _, lid := range body.LabelIDs {
		if trimmed := strings.TrimSpace(lid); trimmed != "" && !isValidResourceID(trimmed) {
			writeError(w, http.StatusBadRequest, "invalid label_id")
			return
		}
	}
	if loc := strings.TrimSpace(body.LocationID); loc != "" && !isValidResourceID(loc) {
		writeError(w, http.StatusBadRequest, "invalid location_id")
		return
	}

	wantSet := make(map[string]bool, len(body.CandidateIDs))
	for _, cid := range body.CandidateIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		if !isValidResourceID(cid) {
			writeError(w, http.StatusBadRequest, "invalid candidate_id")
			return
		}
		wantSet[cid] = true
	}
	if len(body.CandidateIDs) > 0 && len(wantSet) == 0 {
		writeError(w, http.StatusBadRequest, "invalid candidate_id")
		return
	}

	minConf := strings.ToLower(strings.TrimSpace(body.MinConfidence))
	if minConf == "" {
		minConf = "all"
	}
	if minConf != "all" && minConf != "medium" && minConf != "high" {
		writeError(w, http.StatusBadRequest, "invalid min_confidence")
		return
	}

	skipDupes := body.SkipDuplicates == nil || *body.SkipDuplicates
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}

	var createdItems []*db.Item
	skippedDuplicates := 0
	err := func() error {
		mu := s.scanConfirmLock(uid, sid)
		mu.Lock()
		defer mu.Unlock()

		sess, gErr := s.Store.GetScanSession(r.Context(), sid)
		if gErr != nil {
			return gErr
		}

		existingCounts := make(map[string]int)
		if skipDupes {
			sigs, sigErr := s.Store.ListItemSignatures(r.Context())
			if sigErr != nil {
				return sigErr
			}
			for _, sig := range sigs {
				for _, k := range itemDuplicateMatchKeys(sig.SeriesName, sig.VolumeNumber, sig.Title, sig.Authors, sig.ISBN10, sig.ISBN13) {
					existingCounts[k]++
				}
			}
		}
		sessionSeenCounts := make(map[string]int)

		locID := strings.TrimSpace(body.LocationID)
		if locID == "" {
			locID = sess.DefaultLocationID
		}

		var batchConfirms []db.ScanCandidateConfirm
		_, hasBatchStore := s.Store.(db.BatchScanStore)
		for _, cand := range sess.Candidates {
			if r.Context().Err() != nil {
				break
			}
			if cand.Status != "pending" {
				continue
			}
			if len(wantSet) > 0 {
				if !wantSet[cand.ID] {
					continue
				}
			} else if !meetsConfidence(cand.Confidence, minConf) {
				continue
			}

			title := strings.TrimSpace(cand.Title)
			if title == "" {
				continue
			}

			cleanCandISBN := vision.SanitizeISBN(cand.ISBN)
			var candISBN10, candISBN13 string
			switch len(cleanCandISBN) {
			case 10:
				candISBN10 = cleanCandISBN
			case 13:
				candISBN13 = cleanCandISBN
			}
			if skipDupes {
				keys := itemDuplicateMatchKeys(cand.SeriesName, cand.VolumeNumber, title, cand.Authors, candISBN10, candISBN13)
				maxExisting := 0
				for _, k := range keys {
					sessionSeenCounts[k]++
					if existingCounts[k] >= sessionSeenCounts[k] && existingCounts[k] > maxExisting {
						maxExisting = existingCounts[k]
					}
				}
				if maxExisting > 0 {
					if sErr := s.Store.SetScanCandidateStatus(r.Context(), sid, cand.ID, "skipped"); sErr == nil {
						skippedDuplicates++
					} else if r.Context().Err() != nil {
						break
					}
					continue
				}
			}
			in := db.ItemInput{
				Title:           title,
				Subtitle:        cand.Subtitle,
				ItemType:        cand.ItemType,
				SeriesName:      cand.SeriesName,
				VolumeNumber:    cand.VolumeNumber,
				Authors:         cand.Authors,
				Illustrators:    cand.Illustrators,
				Publisher:       cand.Publisher,
				ISBN10:          candISBN10,
				ISBN13:          candISBN13,
				Language:        cand.Language,
				LocationID:      locID,
				ReadingStatus:   "unread",
				EnrichStatus:    "pending",
				ScanCandidateID: cand.ID,
				LabelIDs:        body.LabelIDs,
			}
			item, cErr := s.Store.CreateItem(r.Context(), in)
			if cErr != nil {
				continue
			}
			if hasBatchStore {
				batchConfirms = append(batchConfirms, db.ScanCandidateConfirm{
					CandidateID: cand.ID,
					ItemID:      item.ID,
					Edited:      in,
				})
				createdItems = append(createdItems, item)
				continue
			}
			if cfErr := s.Store.ConfirmScanCandidate(r.Context(), sid, cand.ID, item.ID, in); cfErr != nil {
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				_ = s.Store.DeleteItem(cleanupCtx, item.ID)
				cancelCleanup()
				continue
			}
			createdItems = append(createdItems, item)
		}
		if hasBatchStore && len(batchConfirms) > 0 {
			bs := s.Store.(db.BatchScanStore)
			if bErr := bs.ConfirmScanCandidatesBatch(r.Context(), sid, batchConfirms); bErr != nil {
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				for _, it := range createdItems {
					_ = s.Store.DeleteItem(cleanupCtx, it.ID)
				}
				cancelCleanup()
				return bErr
			}
		}
		return nil
	}()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Enrich != nil {
		for _, it := range createdItems {
			s.Enrich.Enqueue(r.Context(), it.ID)
		}
	}

	updatedSess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"confirmed_count":    len(createdItems),
		"skipped_duplicates": skippedDuplicates,
		"items":              createdItems,
		"session":            updatedSess,
	})
}

// itemDuplicateMatchKeys generates deduplicated match keys with ISBN-10/ISBN-13
// cross-format canonicalization so legacy or scanned ISBN-10 entries match ISBN-13 records.
func itemDuplicateMatchKeys(seriesName, volumeNumber, title, authors, isbn10, isbn13 string) []string {
	base := vision.BookMatchKeys(seriesName, volumeNumber, title, authors, "")
	n10 := db.NormalizeISBN(isbn10)
	n13 := db.NormalizeISBN(isbn13)
	switch {
	case len(n10) == 13 && n13 == "":
		n13, n10 = n10, ""
	case len(n13) == 10 && n10 == "":
		n10, n13 = n13, ""
	case len(n10) == 13 && len(n13) == 10:
		n10, n13 = n13, n10
	}

	seen := make(map[string]bool, len(base)+2)
	out := make([]string, 0, len(base)+2)
	add := func(k string) {
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if db.ValidateISBN13(n13) {
		add("isbn:" + n13)
	}
	if db.ValidateISBN10(n10) {
		if derived := db.ISBN10ToISBN13(n10); derived != "" {
			add("isbn:" + derived)
		} else {
			add("isbn:" + n10)
		}
	}
	for _, k := range base {
		add(k)
	}
	return out
}

func (s *Server) handleSkipBatch(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if !isValidResourceID(sid) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	var body struct {
		CandidateIDs []string `json:"candidate_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if len(body.CandidateIDs) > maxBatchCandidateIDs {
		writeError(w, http.StatusBadRequest, "too many candidate_ids")
		return
	}
	wantSet := make(map[string]bool, len(body.CandidateIDs))
	for _, cid := range body.CandidateIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		if !isValidResourceID(cid) {
			writeError(w, http.StatusBadRequest, "invalid candidate_id")
			return
		}
		wantSet[cid] = true
	}
	if len(body.CandidateIDs) > 0 && len(wantSet) == 0 {
		writeError(w, http.StatusBadRequest, "invalid candidate_id")
		return
	}
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	canceled := false
	err := func() error {
		mu := s.scanConfirmLock(uid, sid)
		mu.Lock()
		defer mu.Unlock()
		sess, gErr := s.Store.GetScanSession(r.Context(), sid)
		if gErr != nil {
			return gErr
		}
		for _, cand := range sess.Candidates {
			if r.Context().Err() != nil {
				canceled = true
				return nil
			}
			if cand.Status != "pending" {
				continue
			}
			if len(wantSet) > 0 && !wantSet[cand.ID] {
				continue
			}
			if sErr := s.Store.SetScanCandidateStatus(r.Context(), sid, cand.ID, "skipped"); sErr != nil && !errors.Is(sErr, db.ErrNotFound) {
				return sErr
			}
		}
		return nil
	}()
	if canceled {
		writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "skip batch canceled")
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	updatedSess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updatedSess)
}

func meetsConfidence(actual, minRequired string) bool {
	rank := func(c string) int {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "high":
			return 3
		case "medium":
			return 2
		default:
			return 1
		}
	}
	switch minRequired {
	case "high":
		return rank(actual) >= 3
	case "medium":
		return rank(actual) >= 2
	default:
		return true
	}
}

func (s *Server) handleAddScanCandidate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if !isValidResourceID(sid) {
		writeError(w, http.StatusBadRequest, "invalid scan id")
		return
	}
	sess, err := s.Store.GetScanSession(r.Context(), sid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if sess.Status == "failed" {
		writeCodeError(w, http.StatusConflict, "SCAN_SESSION_FAILED", "cannot add candidates to a failed scan session")
		return
	}
	var body struct {
		Title        string `json:"title"`
		SeriesName   string `json:"series_name"`
		VolumeNumber string `json:"volume_number"`
		Authors      string `json:"authors"`
		Publisher    string `json:"publisher"`
		ItemType     string `json:"item_type"`
		Language     string `json:"language"`
		ISBN         string `json:"isbn"`
		Box2D        [4]int `json:"box_2d"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Title) == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	if len(body.Title) > maxItemTitleLen ||
		len(body.SeriesName) > 300 ||
		len(body.VolumeNumber) > maxItemShortFieldLen ||
		len(body.Authors) > maxItemTextLen ||
		len(body.Publisher) > 300 ||
		len(body.ItemType) > maxItemShortFieldLen ||
		len(body.Language) > maxItemCodeLen ||
		len(body.ISBN) > maxItemCodeLen {
		writeError(w, http.StatusBadRequest, "candidate field exceeds max length")
		return
	}
	for _, f := range []string{body.Title, body.SeriesName, body.VolumeNumber, body.Authors, body.Publisher, body.ItemType, body.Language, body.ISBN} {
		if hasInvalidUTF8OrNUL(f) {
			writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
			return
		}
	}
	if !isValidBox2D(body.Box2D) {
		writeError(w, http.StatusBadRequest, "invalid box_2d bounds")
		return
	}
	cand, err := s.Store.AddScanCandidate(r.Context(), sid, db.ScanCandidateInput{
		BoxYMin:      body.Box2D[0],
		BoxXMin:      body.Box2D[1],
		BoxYMax:      body.Box2D[2],
		BoxXMax:      body.Box2D[3],
		Title:        body.Title,
		SeriesName:   body.SeriesName,
		VolumeNumber: body.VolumeNumber,
		Authors:      body.Authors,
		Publisher:    body.Publisher,
		ItemType:     body.ItemType,
		Language:     body.Language,
		ISBN:         body.ISBN,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sess, _ = s.Store.GetScanSession(r.Context(), sid)
	writeJSON(w, http.StatusCreated, map[string]any{
		"candidate": cand,
		"session":   sess,
	})
}

func (s *Server) lookupRecentScan(key string) string {
	s.recentScanMu.Lock()
	defer s.recentScanMu.Unlock()
	ent, ok := s.recentScans[key]
	if !ok {
		return ""
	}
	if !time.Now().Before(ent.ExpiresAt) {
		delete(s.recentScans, key)
		return ""
	}
	return ent.SessionID
}

func (s *Server) recordRecentScan(key, sessionID string) {
	s.recentScanMu.Lock()
	defer s.recentScanMu.Unlock()
	if s.recentScans == nil {
		s.recentScans = make(map[string]recentScanEntry)
	}
	if _, exists := s.recentScans[key]; !exists && len(s.recentScans) >= maxRecentScans {
		now := time.Now()
		for k, v := range s.recentScans {
			if !now.Before(v.ExpiresAt) {
				delete(s.recentScans, k)
			}
		}
		if len(s.recentScans) >= maxRecentScans {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, v := range s.recentScans {
				if first || v.ExpiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.ExpiresAt
					first = false
				}
			}
			if oldestKey != "" {
				delete(s.recentScans, oldestKey)
			}
		}
	}
	s.recentScans[key] = recentScanEntry{
		SessionID: sessionID,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
}

func isValidBox2D(box [4]int) bool {
	ymin, xmin, ymax, xmax := box[0], box[1], box[2], box[3]
	if ymin < 0 || xmin < 0 || ymax > 1000 || xmax > 1000 {
		return false
	}
	return ymin <= ymax && xmin <= xmax
}

func clampBox2D(box [4]int) [4]int {
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 1000 {
			return 1000
		}
		return v
	}
	ymin := clamp(box[0])
	xmin := clamp(box[1])
	ymax := clamp(box[2])
	xmax := clamp(box[3])
	if ymin > ymax {
		ymin, ymax = ymax, ymin
	}
	if xmin > xmax {
		xmin, xmax = xmax, xmin
	}
	return [4]int{ymin, xmin, ymax, xmax}
}

func imageExtForMime(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ""
	}
}
