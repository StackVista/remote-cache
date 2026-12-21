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

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/config"
	"remote-cache/internal/metrics"
	"remote-cache/internal/server"
	"remote-cache/internal/settings"
	"remote-cache/internal/store"
	"remote-cache/internal/upload"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	fail := func(msg string, args ...any) {
		log.Error(msg, args...)
		os.Exit(1)
	}

	cfg, err := settings.FromEnv(os.Getenv)
	if err != nil {
		fail("invalid config", "err", err)
	}

	users, err := config.NewWatcher(cfg.UsersFile)
	if err != nil {
		fail("load users config", "path", cfg.UsersFile, "err", err)
	}
	log.Info("loaded users", "count", users.Snapshot().Len(), "path", cfg.UsersFile)

	c, janitor, err := buildCache(cfg.Storage, log)
	if err != nil {
		fail("init cache", "backend", cfg.Storage.Backend, "err", err)
	}
	spoolDir, err := upload.PrepareDir(cfg.SpoolBase)
	if err != nil {
		fail("prepare spool dir", "err", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go users.Run(ctx, time.Minute, log)
	if janitor != nil {
		go janitor.Run(ctx, 30*time.Second)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           server.New(c, auth.New(users), metrics.New(), log, cfg.Limits, spoolDir),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	log.Info("starting remote-cache", "addr", cfg.ListenAddr, "backend", cfg.Storage.Backend)

	if err := serve(ctx, srv, 25*time.Second, log); err != nil {
		fail("listen", "err", err)
	}
}

// serve runs srv until ctx ends, then waits up to grace for in-flight requests.
func serve(ctx context.Context, srv *http.Server, grace time.Duration, log *slog.Logger) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("shutdown", "err", err)
		}
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return nil
}

func buildCache(st settings.Storage, log *slog.Logger) (*cache.Cache, *store.Janitor, error) {
	// settings allows only disk and s3.
	if st.Backend == "s3" {
		client, err := store.NewS3Client(context.Background(), st.S3PathStyle)
		if err != nil {
			return nil, nil, err
		}
		main := store.NewS3Store(client, st.S3Bucket, st.S3Prefix+"main/")
		pr := store.NewS3Store(client, st.S3Bucket, st.S3Prefix+"pr/")
		log.Info("s3 backend", "bucket", st.S3Bucket, "prefix", st.S3Prefix)
		return withDiskTier(st, main, pr, log)
	}
	var opts []store.DiskOption
	if st.DiskMaxBytes > 0 {
		opts = append(opts, store.WithAccessTracking())
	}
	main, err := store.NewDiskStore(filepath.Join(st.DiskDir, "main"), opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("disk main: %w", err)
	}
	pr, err := store.NewDiskStore(filepath.Join(st.DiskDir, "pr"), append(opts, store.WithEvictFirst())...)
	if err != nil {
		return nil, nil, fmt.Errorf("disk pr: %w", err)
	}
	log.Info("disk backend", "root", st.DiskDir, "max_bytes", st.DiskMaxBytes)
	if st.DiskMaxBytes > 0 {
		if n := main.CleanTemp() + pr.CleanTemp(); n > 0 {
			log.Info("removed staging files left by a previous run", "count", n)
		}
		janitor := store.NewJanitor(st.DiskMaxBytes, log, main, pr)
		janitor.GuardWrites()
		return cache.New(main, pr), janitor, nil
	}
	return withDiskTier(st, main, pr, log)
}

// withDiskTier puts a size-capped local disk cache in front of each level's
// backing store. Levels get separate tiers so the role routing is unchanged.
func withDiskTier(st settings.Storage, main, pr store.Store, log *slog.Logger) (*cache.Cache, *store.Janitor, error) {
	if st.TierDir == "" {
		return cache.New(main, pr), nil, nil
	}
	fastMain, err := store.NewDiskStore(filepath.Join(st.TierDir, "main"), store.WithAccessTracking())
	if err != nil {
		return nil, nil, fmt.Errorf("disk tier main: %w", err)
	}
	fastPR, err := store.NewDiskStore(filepath.Join(st.TierDir, "pr"), store.WithAccessTracking(), store.WithEvictFirst())
	if err != nil {
		return nil, nil, fmt.Errorf("disk tier pr: %w", err)
	}
	if n := fastMain.CleanTemp() + fastPR.CleanTemp(); n > 0 {
		log.Info("removed staging files left by a previous run", "count", n)
	}
	janitor := store.NewJanitor(st.TierMaxBytes, log, fastMain, fastPR)
	opts := func(low bool) []store.TieredOption {
		return []store.TieredOption{
			store.WithLogger(log),
			store.WithReserver(janitor.ReserverFor(low)),
			store.WithCacheable(cache.Immutable),
			store.WithMaxObjectBytes(st.TierMaxBytes / 10),
		}
	}
	log.Info("disk tier", "dir", st.TierDir, "max_bytes", st.TierMaxBytes)
	return cache.New(store.NewTieredStore(fastMain, main, opts(false)...), store.NewTieredStore(fastPR, pr, opts(true)...)), janitor, nil
}
