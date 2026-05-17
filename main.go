package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"cache-nx/internal/auth"
	"cache-nx/internal/cache"
	"cache-nx/internal/config"
	"cache-nx/internal/metrics"
	"cache-nx/internal/server"
	"cache-nx/internal/store"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	addr := envOr("LISTEN_ADDR", ":3000")
	backend := envOr("STORAGE_BACKEND", "disk")
	usersPath := os.Getenv("USERS_CONFIG_FILE")
	if usersPath == "" {
		log.Error("USERS_CONFIG_FILE is required")
		os.Exit(1)
	}

	users, err := config.NewWatcher(usersPath)
	if err != nil {
		log.Error("load users config", "path", usersPath, "err", err)
		os.Exit(1)
	}
	log.Info("loaded users", "count", users.Snapshot().Len(), "path", usersPath)

	c, err := buildCache(backend, log)
	if err != nil {
		log.Error("init cache", "backend", backend, "err", err)
		os.Exit(1)
	}

	a := auth.New(users)
	m := metrics.New()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go users.Run(ctx, time.Minute, log)

	srv := &http.Server{
		Addr:              addr,
		Handler:           server.New(c, a, m, log),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Info("starting cache-nx", "addr", addr, "backend", backend)

	go func() {
		<-ctx.Done()
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("shutdown", "err", err)
		}
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("listen", "err", err)
		os.Exit(1)
	}
}

func buildCache(backend string, log *slog.Logger) (*cache.Cache, error) {
	switch backend {
	case "disk":
		root := envOr("CACHE_DIR", "./data")
		main, err := store.NewDiskStore(filepath.Join(root, "main"))
		if err != nil {
			return nil, fmt.Errorf("disk main: %w", err)
		}
		pr, err := store.NewDiskStore(filepath.Join(root, "pr"))
		if err != nil {
			return nil, fmt.Errorf("disk pr: %w", err)
		}
		log.Info("disk backend", "root", root)
		return cache.New(main, pr), nil
	case "s3":
		bucket := os.Getenv("S3_BUCKET")
		if bucket == "" {
			return nil, fmt.Errorf("S3_BUCKET is required when STORAGE_BACKEND=s3")
		}
		prefix := os.Getenv("S3_PREFIX")
		client, err := store.NewS3Client(context.Background())
		if err != nil {
			return nil, err
		}
		main := store.NewS3Store(client, bucket, prefix+"main/")
		pr := store.NewS3Store(client, bucket, prefix+"pr/")
		log.Info("s3 backend", "bucket", bucket, "prefix", prefix)
		return cache.New(main, pr), nil
	default:
		return nil, fmt.Errorf("unknown STORAGE_BACKEND %q (want disk|s3)", backend)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
