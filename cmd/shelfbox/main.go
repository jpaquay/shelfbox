package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/api"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
	"github.com/jpaquay/shelfbox/web"
)

const (
	startupResumeEnrichLimit = 2000
	defaultShutdownTimeout   = 10 * time.Second
)

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func isValidPort(port string) bool {
	if port == "" || hasControlChar(port) {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}

func validateStartupConfig(cfg config.Config) error {
	if hasControlChar(cfg.AuthMode) {
		return fmt.Errorf("invalid AUTH_MODE %q (contains control characters)", crypto.RedactSecrets(cfg.AuthMode))
	}
	authMode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
	if authMode == "" {
		authMode = "none"
	}
	if authMode != "none" && authMode != "firebase" {
		return fmt.Errorf("invalid AUTH_MODE %q (expected none or firebase)", crypto.RedactSecrets(cfg.AuthMode))
	}

	if hasControlChar(cfg.StorageBackend) {
		return fmt.Errorf("invalid STORAGE_BACKEND %q (contains control characters)", crypto.RedactSecrets(cfg.StorageBackend))
	}
	storageBackend := strings.ToLower(strings.TrimSpace(cfg.StorageBackend))
	if storageBackend == "" {
		storageBackend = "sqlite"
	}
	if storageBackend != "sqlite" && storageBackend != "firestore" {
		return fmt.Errorf("invalid STORAGE_BACKEND %q (expected sqlite or firestore)", crypto.RedactSecrets(cfg.StorageBackend))
	}

	if hasControlChar(cfg.Host) {
		return errors.New("HOST contains invalid control characters")
	}
	if strings.IndexFunc(strings.TrimSpace(cfg.Host), unicode.IsSpace) >= 0 {
		return errors.New("HOST contains invalid whitespace")
	}
	if hasControlChar(cfg.Port) {
		return fmt.Errorf("invalid PORT %q (contains control characters)", crypto.RedactSecrets(cfg.Port))
	}
	if cfg.Port != "" && !isValidPort(strings.TrimSpace(cfg.Port)) {
		return fmt.Errorf("invalid PORT %q (expected 1-65535)", crypto.RedactSecrets(cfg.Port))
	}

	if authMode == "firebase" && storageBackend != "firestore" {
		return errors.New("AUTH_MODE=firebase requires STORAGE_BACKEND=firestore (SQLite is single-tenant)")
	}
	if err := auth.ValidateSessionSecret(authMode, cfg.SessionSecret); err != nil {
		return err
	}
	if hasControlChar(cfg.SessionSecret) {
		return errors.New("SESSION_SECRET contains invalid control characters")
	}
	if hasControlChar(cfg.KeyEncryptionSecret) {
		return errors.New("KEY_ENCRYPTION_SECRET contains invalid control characters")
	}
	if hasControlChar(cfg.GCSBucket) {
		return errors.New("GCS_BUCKET contains invalid control characters")
	}
	if gcsBucket := strings.TrimSpace(cfg.GCSBucket); gcsBucket != "" && strings.IndexFunc(gcsBucket, unicode.IsSpace) >= 0 {
		return errors.New("GCS_BUCKET contains invalid whitespace")
	}
	if hasControlChar(cfg.FirestoreProjectID) {
		return errors.New("FIRESTORE_PROJECT_ID contains invalid control characters")
	}
	if projID := strings.TrimSpace(cfg.FirestoreProjectID); projID != "" && strings.IndexFunc(projID, unicode.IsSpace) >= 0 {
		return errors.New("FIRESTORE_PROJECT_ID contains invalid whitespace")
	}
	if hasControlChar(cfg.FirestoreDatabaseID) {
		return errors.New("FIRESTORE_DATABASE_ID contains invalid control characters")
	}
	if dbID := strings.TrimSpace(cfg.FirestoreDatabaseID); dbID != "" && strings.IndexFunc(dbID, unicode.IsSpace) >= 0 {
		return errors.New("FIRESTORE_DATABASE_ID contains invalid whitespace")
	}
	if hasControlChar(cfg.GeminiAPIKey) {
		return errors.New("GEMINI_API_KEY contains invalid control characters")
	}
	if hasControlChar(cfg.DataDir) {
		return errors.New("DATA_DIR contains invalid control characters")
	}
	if hasControlChar(cfg.CoversDir) {
		return errors.New("COVERS_DIR contains invalid control characters")
	}
	if hasControlChar(cfg.ScansDir) {
		return errors.New("SCANS_DIR contains invalid control characters")
	}
	if hasControlChar(cfg.DBPath) {
		return errors.New("DB_PATH contains invalid control characters")
	}
	if hasControlChar(cfg.FirebaseProjectID) {
		return errors.New("FIREBASE_PROJECT_ID contains invalid control characters")
	}
	if fbProjID := strings.TrimSpace(cfg.FirebaseProjectID); fbProjID != "" && strings.IndexFunc(fbProjID, unicode.IsSpace) >= 0 {
		return errors.New("FIREBASE_PROJECT_ID contains invalid whitespace")
	}
	if hasControlChar(cfg.VertexProjectID) {
		return errors.New("VERTEX_PROJECT_ID contains invalid control characters")
	}
	if vProjID := strings.TrimSpace(cfg.VertexProjectID); vProjID != "" && strings.IndexFunc(vProjID, unicode.IsSpace) >= 0 {
		return errors.New("VERTEX_PROJECT_ID contains invalid whitespace")
	}
	if hasControlChar(cfg.VertexLocation) {
		return errors.New("VERTEX_LOCATION contains invalid control characters")
	}
	if vLoc := strings.TrimSpace(cfg.VertexLocation); vLoc != "" && strings.IndexFunc(vLoc, unicode.IsSpace) >= 0 {
		return errors.New("VERTEX_LOCATION contains invalid whitespace")
	}
	if hasControlChar(cfg.AIBackend) {
		return fmt.Errorf("invalid AI_BACKEND %q (contains control characters)", crypto.RedactSecrets(cfg.AIBackend))
	}
	if hasControlChar(cfg.FirebaseAPIKey) {
		return errors.New("FIREBASE_API_KEY contains invalid control characters")
	}
	if hasControlChar(cfg.FirebaseAuthDomain) {
		return errors.New("FIREBASE_AUTH_DOMAIN contains invalid control characters")
	}
	if authDomain := strings.TrimSpace(cfg.FirebaseAuthDomain); authDomain != "" && strings.IndexFunc(authDomain, unicode.IsSpace) >= 0 {
		return errors.New("FIREBASE_AUTH_DOMAIN contains invalid whitespace")
	}
	if hasControlChar(cfg.FirebaseAppID) {
		return errors.New("FIREBASE_APP_ID contains invalid control characters")
	}
	if appID := strings.TrimSpace(cfg.FirebaseAppID); appID != "" && strings.IndexFunc(appID, unicode.IsSpace) >= 0 {
		return errors.New("FIREBASE_APP_ID contains invalid whitespace")
	}
	if hasControlChar(cfg.PublicBaseURL) {
		return errors.New("PUBLIC_BASE_URL contains invalid control characters")
	}
	if pubURL := strings.TrimSpace(cfg.PublicBaseURL); pubURL != "" && strings.IndexFunc(pubURL, unicode.IsSpace) >= 0 {
		return errors.New("PUBLIC_BASE_URL contains invalid whitespace")
	}
	if hasControlChar(cfg.LiveVoice) {
		return errors.New("GEMINI_LIVE_VOICE contains invalid control characters")
	}
	vaultRequired := authMode == "firebase" || storageBackend == "firestore"
	if _, vErr := crypto.NewKeyVault(cfg.KeyEncryptionSecret, vaultRequired); vErr != nil {
		return vErr
	}
	return nil
}

func newHTTPServer(ctx context.Context, cfg config.Config, handler http.Handler) *http.Server {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || hasControlChar(cfg.Host) || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
		host = config.DefaultHost
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		if addr, err := netip.ParseAddr(host[1 : len(host)-1]); err == nil && addr.Is6() && !addr.Is4In6() {
			host = host[1 : len(host)-1]
		}
	}
	port := strings.TrimSpace(cfg.Port)
	if hasControlChar(cfg.Port) || !isValidPort(port) {
		port = config.DefaultPort
	} else {
		p, _ := strconv.Atoi(port)
		port = strconv.Itoa(p)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if handler == nil {
		handler = http.NewServeMux()
	}
	return &http.Server{
		Addr:              net.JoinHostPort(host, port),
		Handler:           handler,
		BaseContext:       func(_ net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      time.Duration(cfg.EffectiveHTTPWriteTimeoutSec()) * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

func serveWithShutdown(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration) error {
	if srv == nil || ln == nil {
		if ln != nil {
			_ = ln.Close()
		}
		return errors.New("http server and listener are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}
	if ctx.Err() != nil {
		_ = ln.Close()
		return nil
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server failed: %w", err)
		}
		return nil
	case <-ctx.Done():
		log.Println("Shutting down ShelfBox...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = srv.Close()
		}
		serveErr := <-errCh
		if shutdownErr != nil {
			return fmt.Errorf("http server shutdown error: %w", shutdownErr)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("http server failed during shutdown: %w", serveErr)
		}
		return nil
	}
}

func resumePendingEnrichment(ctx context.Context, wg *sync.WaitGroup, store db.Store, enricher *enrich.Service, limit int) {
	if store == nil || enricher == nil || limit <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		if ctx.Err() != nil {
			return
		}
		defCtx := db.WithUserID(ctx, db.DefaultUserID)
		ids, qErr := store.ListItemsNeedingEnrichment(defCtx, limit)
		if qErr != nil || len(ids) == 0 || ctx.Err() != nil {
			return
		}
		log.Printf("Resuming background enrichment for %d items", len(ids))
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			enricher.Enqueue(defCtx, id)
		}
	}()
}

func redactStartupErr(prefix string, err error) error {
	safePrefix := crypto.RedactSecrets(prefix)
	if err == nil {
		return errors.New(safePrefix)
	}
	return fmt.Errorf("%s: %s", safePrefix, crypto.RedactSecrets(err.Error()))
}

func run(ctx context.Context, cfg config.Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStartupConfig(cfg); err != nil {
		return fmt.Errorf("startup config error: %w", err)
	}

	storageBackend := strings.ToLower(strings.TrimSpace(cfg.StorageBackend))
	if storageBackend == "" {
		storageBackend = "sqlite"
	}
	authMode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
	if authMode == "" {
		authMode = "none"
	}
	cfg.StorageBackend = storageBackend
	cfg.AuthMode = authMode

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var (
		store db.Store
		err   error
	)
	if storageBackend == "firestore" {
		fsProjID := strings.TrimSpace(cfg.FirestoreProjectID)
		fsDBID := strings.TrimSpace(cfg.FirestoreDatabaseID)
		store, err = db.OpenFirestore(runCtx, fsProjID, fsDBID)
		if err != nil {
			return redactStartupErr("open firestore", err)
		}
		log.Printf("Using Firestore backend (project=%s database=%s)", fsProjID, fsDBID)
	} else {
		if err := os.MkdirAll(cfg.CoversDir, 0o750); err != nil {
			return redactStartupErr("create covers dir", err)
		}
		if err := os.MkdirAll(cfg.ScansDir, 0o750); err != nil {
			return redactStartupErr("create scans dir", err)
		}
		store, err = db.Open(runCtx, cfg.DBPath)
		if err != nil {
			return redactStartupErr("open sqlite db", err)
		}
		log.Printf("Using SQLite backend (db=%s)", cfg.DBPath)
	}
	defer store.Close()

	var blobs blob.Store
	if gcsBucket := strings.TrimSpace(cfg.GCSBucket); gcsBucket != "" {
		gcsBlobs, gErr := blob.NewGCSStore(runCtx, gcsBucket)
		if gErr != nil {
			return redactStartupErr("open gcs blob store", gErr)
		}
		blobs = gcsBlobs
		log.Printf("Using GCS media bucket (gs://%s)", gcsBucket)
	} else {
		blobs = blob.NewLocalStore(cfg.DataDir)
	}
	defer blobs.Close()

	serverTarget, tErr := aiclient.ResolveServer(cfg.AIBackend, cfg.GeminiAPIKey, cfg.VertexProjectID, cfg.VertexLocation)
	if tErr != nil {
		if !errors.Is(tErr, aiclient.ErrNoBackendConfigured) {
			return redactStartupErr("AI backend config error", tErr)
		}
		log.Printf("No server AI backend configured (users must connect their own Gemini API key in Settings)")
	} else {
		if serverTarget.IsVertex() {
			log.Printf("Using server AI backend: %s (project=%s location=%s)", serverTarget.Backend, serverTarget.Project, serverTarget.Location)
		} else {
			log.Printf("Using server AI backend: %s", serverTarget.Backend)
		}
	}

	analyzer := vision.NewGeminiAnalyzer(cfg.GeminiAPIKey, cfg.VisionModel)
	analyzer.ServerTarget = serverTarget
	analyzer.ApplyConfig(cfg)
	enricher := enrich.NewService(store, cfg.CoversDir, cfg.GeminiAPIKey, cfg.SummaryModel, blobs)
	enricher.ServerTarget = serverTarget
	if enricher.GeminiSummary != nil {
		enricher.GeminiSummary.ServerTarget = serverTarget
		enricher.GeminiSummary.EnableSearchGrounding = cfg.EnableGeminiSearchGrounding
		enricher.GeminiSummary.SummaryThinkingLevel = cfg.GeminiSummaryThinkingLevel
		enricher.GeminiSummary.SummaryMaxOutputTokens = cfg.GeminiSummaryMaxOutputTokens
	}
	enricher.Start(runCtx)
	defer enricher.Stop()

	// Resume any incomplete/pending enrichment items after pod restarts on single-tenant SQLite.
	var resumeWG sync.WaitGroup
	defer resumeWG.Wait()
	// Cancel runCtx BEFORE resumeWG.Wait() and enricher.Stop() on any early return (LIFO defers).
	defer cancelRun()
	if storageBackend == "sqlite" {
		resumePendingEnrichment(runCtx, &resumeWG, store, enricher, startupResumeEnrichLimit)
	}

	srv, sErr := api.NewServerWithError(cfg, store, analyzer, enricher, web.Assets, blobs)
	if sErr != nil {
		return redactStartupErr("server init error", sErr)
	}

	// Keep HTTP BaseContext alive during graceful shutdown drain; cancel it only after run() exits.
	httpBaseCtx, cancelHTTPBase := context.WithCancel(context.Background())
	defer cancelHTTPBase()

	httpServer := newHTTPServer(httpBaseCtx, cfg, srv.Handler())
	ln, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		return redactStartupErr("listen "+httpServer.Addr, err)
	}

	log.Printf("ShelfBox listening on http://%s (backend=%s auth=%s)", httpServer.Addr, storageBackend, authMode)
	return serveWithShutdown(runCtx, httpServer, ln, defaultShutdownTimeout)
}

func main() {
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, cfg)
	stop()
	if err != nil {
		log.Fatal(crypto.RedactSecrets(err.Error()))
	}
}
