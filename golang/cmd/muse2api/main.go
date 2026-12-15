package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"muse2api/internal/api"
	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/store"
	"muse2api/internal/timing"
)

func main() {
	log.SetFlags(log.LstdFlags)

	cfg := config.Load()
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("failed to initialize directories: %v", err)
	}
	if err := os.MkdirAll(cfg.ThumbnailsDir(), 0o755); err != nil {
		log.Fatalf("failed to initialize thumbnails directory: %v", err)
	}

	st := store.New(cfg)
	eng := engine.New(cfg)
	qp := timing.NewQueuePolicy(filepath.Join(cfg.DataDir(), "generation-queue.json"))
	srv := api.NewServer(cfg, st, eng, qp, cfg.BaseDir)

	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	srv.Startup(daemonCtx)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("muse2api (Go) listening on http://%s (base=%s)", addr, cfg.BaseDir)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-sigCtx.Done():
		log.Printf("shutdown signal received, stopping server...")
	case err := <-errCh:
		if err != nil {
			log.Printf("http server error: %v", err)
		}
	}

	daemonCancel()
	if srv.Webhooks != nil {
		srv.Webhooks.Close()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http server shutdown error: %v", err)
	}

	eng.Stop()
	log.Printf("muse2api stopped cleanly")
}
