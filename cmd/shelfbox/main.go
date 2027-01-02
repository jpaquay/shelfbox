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
	"unicode/utf8"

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

func hasEdgeUnicodeSpace(s string) bool {
	if s == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(first) || unicode.IsSpace(last)
}

func validateNoControlOrBadUTF8(name, value string) error {
	if hasControlChar(value) {
		return fmt.Errorf("%s contains invalid control characters", name)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s contains invalid UTF-8", name)
	}
	return nil
}

func validateTokenField(name, value string) error {
	if err := validateNoControlOrBadUTF8(name, value); err != nil {
		return err
	}
	trimmed := strings.Trim(value, " ")
	if trimmed != "" && (hasEdgeUnicodeSpace(trimmed) || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0) {
		return fmt.Errorf("%s contains invalid whitespace", name)
	}
	return nil
}

func isValidPort(port string) bool {
	if port == "" || hasControlChar(port) || !utf8.ValidString(port) {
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
	if !utf8.ValidString(cfg.AuthMode) {
		return errors.New("AUTH_MODE contains invalid UTF-8")
	}
	if hasEdgeUnicodeSpace(strings.Trim(cfg.AuthMode, " ")) {
		return errors.New("AUTH_MODE contains invalid whitespace")
	}
	authMode := strings.ToLower(strings.Trim(cfg.AuthMode, " "))
	if authMode == "" {
		authMode = "none"
	}
	if authMode != "none" && authMode != "firebase" {
		return fmt.Errorf("invalid AUTH_MODE %q (expected none or firebase)", crypto.RedactSecrets(cfg.AuthMode))
	}

	if hasControlChar(cfg.StorageBackend) {
		return fmt.Errorf("invalid STORAGE_BACKEND %q (contains control characters)", crypto.RedactSecrets(cfg.StorageBackend))
	}
	if !utf8.ValidString(cfg.StorageBackend) {
		return errors.New("STORAGE_BACKEND contains invalid UTF-8")
	}
	if hasEdgeUnicodeSpace(strings.Trim(cfg.StorageBackend, " ")) {
		return errors.New("STORAGE_BACKEND contains invalid whitespace")
	}
	storageBackend := strings.ToLower(strings.Trim(cfg.StorageBackend, " "))
	if storageBackend == "" {
		storageBackend = "sqlite"
	}
	if storageBackend != "sqlite" && storageBackend != "firestore" {
		return fmt.Errorf("invalid STORAGE_BACKEND %q (expected sqlite or firestore)", crypto.RedactSecrets(cfg.StorageBackend))
	}

	if err := validateTokenField("HOST", cfg.Host); err != nil {
		return err
	}
	if hasControlChar(cfg.Port) {
		return fmt.Errorf("invalid PORT %q (contains control characters)", crypto.RedactSecrets(cfg.Port))
	}
	if !utf8.ValidString(cfg.Port) {
		return errors.New("PORT contains invalid UTF-8")
	}
	if cfg.Port != "" && !isValidPort(strings.Trim(cfg.Port, " ")) {
		return fmt.Errorf("invalid PORT %q (expected 1-65535)", crypto.RedactSecrets(cfg.Port))
	}

	if authMode == "firebase" && storageBackend != "firestore" {
		return errors.New("AUTH_MODE=firebase requires STORAGE_BACKEND=firestore (SQLite is single-tenant)")
	}
	if err := auth.ValidateSessionSecret(authMode, cfg.SessionSecret); err != nil {
		return err
	}
	if err := validateNoControlOrBadUTF8("SESSION_SECRET", cfg.SessionSecret); err != nil {
		return err
	}
	if err := validateNoControlOrBadUTF8("KEY_ENCRYPTION_SECRET", cfg.KeyEncryptionSecret); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"GCS_BUCKET", cfg.GCSBucket},
		{"FIRESTORE_PROJECT_ID", cfg.FirestoreProjectID},
		{"FIRESTORE_DATABASE_ID", cfg.FirestoreDatabaseID},
		{"FIREBASE_PROJECT_ID", cfg.FirebaseProjectID},
		{"VERTEX_PROJECT_ID", cfg.VertexProjectID},
		{"VERTEX_LOCATION", cfg.VertexLocation},
		{"FIREBASE_AUTH_DOMAIN", cfg.FirebaseAuthDomain},
		{"FIREBASE_APP_ID", cfg.FirebaseAppID},
		{"PUBLIC_BASE_URL", cfg.PublicBaseURL},
	} {
		if err := validateTokenField(field.name, field.value); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"GEMINI_API_KEY", cfg.GeminiAPIKey},
		{"DATA_DIR", cfg.DataDir},
		{"COVERS_DIR", cfg.CoversDir},
		{"SCANS_DIR", cfg.ScansDir},
		{"DB_PATH", cfg.DBPath},
		{"FIREBASE_API_KEY", cfg.FirebaseAPIKey},
		{"GEMINI_LIVE_VOICE", cfg.LiveVoice},
	} {
		if err := validateNoControlOrBadUTF8(field.name, field.value); err != nil {
			return err
		}
	}
	if hasControlChar(cfg.AIBackend) {
		return fmt.Errorf("invalid AI_BACKEND %q (contains control characters)", crypto.RedactSecrets(cfg.AIBackend))
	}
	if !utf8.ValidString(cfg.AIBackend) {
		return errors.New("AI_BACKEND contains invalid UTF-8")
	}
	if trimmedAI := strings.Trim(cfg.AIBackend, " "); trimmedAI != "" && (hasEdgeUnicodeSpace(trimmedAI) || strings.IndexFunc(trimmedAI, unicode.IsSpace) >= 0) {
		return errors.New("AI_BACKEND contains invalid whitespace")
	}
	for _, origin := range cfg.AllowedOrigins {
		if err := validateTokenField("ALLOWED_ORIGINS", origin); err != nil {
			return err
		}
	}
	for _, email := range cfg.UnlimitedEmails {
		if err := validateTokenField("UNLIMITED_EMAILS", email); err != nil {
			return err
		}
	}
	vaultRequired := authMode == "firebase" || storageBackend == "firestore"
	if _, vErr := crypto.NewKeyVault(cfg.KeyEncryptionSecret, vaultRequired); vErr != nil {
		return vErr
	}
	return nil
}

func newHTTPServer(ctx context.Context, cfg config.Config, handler http.Handler) *http.Server {
	host := strings.Trim(cfg.Host, " ")
	if host == "" || hasControlChar(cfg.Host) || !utf8.ValidString(cfg.Host) || hasEdgeUnicodeSpace(host) || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
		host = config.DefaultHost
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		if addr, err := netip.ParseAddr(host[1 : len(host)-1]); err == nil && addr.Is6() && !addr.Is4In6() {
			host = host[1 : len(host)-1]
		}
	}
	port := strings.Trim(cfg.Port, " ")
	if hasControlChar(cfg.Port) || !utf8.ValidString(cfg.Port) || !isValidPort(port) {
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
