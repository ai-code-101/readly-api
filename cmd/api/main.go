// Command api runs the Readly REST API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ai-code-101/readly-api/internal/blob"
	"github.com/ai-code-101/readly-api/internal/config"
	"github.com/ai-code-101/readly-api/internal/db"
	"github.com/ai-code-101/readly-api/internal/httpapi"
	"github.com/ai-code-101/readly-api/internal/store"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}

	var files blob.Store
	if cfg.BlobBucket != "" {
		if files, err = blob.NewGCS(ctx, cfg.BlobBucket); err != nil {
			return err
		}
		log.Info("files stored in Cloud Storage", "bucket", cfg.BlobBucket)
	} else {
		if files, err = blob.NewLocal(cfg.BlobDir); err != nil {
			return err
		}
		log.Info("files stored locally", "dir", cfg.BlobDir)
		if os.Getenv("K_SERVICE") != "" {
			log.Warn("running on Cloud Run without BLOB_BUCKET: audio and picture uploads are disabled")
		}
	}
	if cfg.GoogleClientID == "" {
		log.Warn("GOOGLE_CLIENT_ID not set: Sign in with Google is disabled")
	}

	api := httpapi.New(store.New(pool), httpapi.Options{
		AdminToken:           cfg.AdminToken,
		AllowedOrigins:       cfg.AllowedOrigins,
		MaxEPUBBytes:         cfg.MaxEPUBBytes,
		MaxImageBytes:        cfg.MaxImageBytes,
		Logger:               log,
		SubscriptionHours:    cfg.SubscriptionHours,
		SubscriptionPriceKES: cfg.SubscriptionPriceKES,
		CookieSecure:         cfg.CookieSecure,
		Blob:                 files,
		BlobEphemeral:        cfg.BlobBucket == "" && os.Getenv("K_SERVICE") != "",
		MaxAudioBytes:        cfg.MaxAudioBytes,
		PublicURL:            cfg.PublicURL,
		GoogleClientID:       cfg.GoogleClientID,
	})
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("readly api listening", "addr", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
