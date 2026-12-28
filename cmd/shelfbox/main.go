package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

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

func validateStartupConfig(cfg config.Config) error {
	if cfg.AuthMode == "firebase" && cfg.StorageBackend != "firestore" {
		return errors.New("AUTH_MODE=firebase requires STORAGE_BACKEND=firestore (SQLite is single-tenant)")
	}
	if err := auth.ValidateSessionSecret(cfg.AuthMode, cfg.SessionSecret); err != nil {
		return err
	}
	vaultRequired := cfg.AuthMode == "firebase" || cfg.StorageBackend == "firestore"
	if _, vErr := crypto.NewKeyVault(cfg.KeyEncryptionSecret, vaultRequired); vErr != nil {
		return vErr
	}
	return nil
}

func main() {
	cfg := config.Load()

	if err := validateStartupConfig(cfg); err != nil {
		log.Fatalf("startup config error: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		store db.Store
		err   error
	)
	if cfg.StorageBackend == "firestore" {
		store, err = db.OpenFirestore(ctx, cfg.FirestoreProjectID, cfg.FirestoreDatabaseID)
		if err != nil {
			log.Fatalf("open firestore: %v", err)
		}
		log.Printf("Using Firestore backend (project=%s database=%s)", cfg.FirestoreProjectID, cfg.FirestoreDatabaseID)
	} else {
		if err := os.MkdirAll(cfg.CoversDir, 0o750); err != nil {
			log.Fatalf("create covers dir: %v", err)
		}
		if err := os.MkdirAll(cfg.ScansDir, 0o750); err != nil {
			log.Fatalf("create scans dir: %v", err)
		}
		store, err = db.Open(ctx, cfg.DBPath)
		if err != nil {
			log.Fatalf("open sqlite db: %v", err)
		}
		log.Printf("Using SQLite backend (db=%s)", cfg.DBPath)
	}
	defer store.Close()

	var blobs blob.Store
	if cfg.GCSBucket != "" {
		gcsBlobs, gErr := blob.NewGCSStore(ctx, cfg.GCSBucket)
		if gErr != nil {
			log.Fatalf("open gcs blob store: %v", gErr)
		}
		blobs = gcsBlobs
		log.Printf("Using GCS media bucket (gs://%s)", cfg.GCSBucket)
	} else {
		blobs = blob.NewLocalStore(cfg.DataDir)
	}
	defer blobs.Close()

	serverTarget, tErr := aiclient.ResolveServer(cfg.AIBackend, cfg.GeminiAPIKey, cfg.VertexProjectID, cfg.VertexLocation)
	if tErr != nil {
		if !errors.Is(tErr, aiclient.ErrNoBackendConfigured) {
			log.Fatalf("AI backend config error: %v", tErr)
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
	enricher.Start(ctx)
	defer enricher.Stop()

	// Resume any incomplete/pending enrichment items after pod restarts on single-tenant SQLite.
	if cfg.StorageBackend == "sqlite" {
		go func() {
			defCtx := db.WithUserID(ctx, db.DefaultUserID)
			if ids, qErr := store.ListItemsNeedingEnrichment(defCtx, 2000); qErr == nil && len(ids) > 0 {
				log.Printf("Resuming background enrichment for %d items", len(ids))
				for _, id := range ids {
					enricher.Enqueue(defCtx, id)
				}
			}
		}()
	}

	srv, sErr := api.NewServerWithError(cfg, store, analyzer, enricher, web.Assets, blobs)
	if sErr != nil {
		log.Fatalf("server init error: %v", sErr)
	}

	addr := cfg.Host + ":" + cfg.Port
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		BaseContext:       func(_ net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      time.Duration(cfg.EffectiveHTTPWriteTimeoutSec()) * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go func() {
		log.Printf("ShelfBox listening on http://%s (backend=%s auth=%s)", addr, cfg.StorageBackend, cfg.AuthMode)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server failed: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down ShelfBox...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("http server shutdown error: %v", err)
	}
}
