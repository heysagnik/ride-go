package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/omni/ride/internal/auth"
	"github.com/omni/ride/internal/availability"
	"github.com/omni/ride/internal/coupons"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/leaderboard"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/onboarding"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/partner"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/firebase"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/platform/migrate"
	"github.com/omni/ride/internal/platform/realtime"
	"github.com/omni/ride/internal/platform/storage"
	"github.com/omni/ride/internal/presence"
	"github.com/omni/ride/internal/referral"
	"github.com/omni/ride/internal/rides"
	"github.com/omni/ride/internal/routeplan"
	"github.com/omni/ride/internal/safety"
	"github.com/omni/ride/internal/server"
	"github.com/omni/ride/migrations"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	cfg, err := config.Load()
	if err != nil {
		fatal("load config", err)
	}
	setupLogging(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		if err := serve(ctx, cfg); err != nil {
			fatal("serve", err)
		}
	case "migrate":
		pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.DBPooled)
		if err != nil {
			fatal("connect database", err)
		}
		defer pool.Close()
		if err := migrate.Up(ctx, pool, migrations.FS); err != nil {
			fatal("migrate", err)
		}
	case "ondc-site-verification":
		if len(os.Args) < 3 {
			fatal("usage", errors.New("ondc-site-verification <request_id>"))
		}
		keys, err := ondc.NewKeys(cfg.ONDC.SubscriberID, cfg.ONDC.UniqueKeyID, cfg.ONDC.SigningPrivateKey, cfg.ONDC.SigningPublicKey)
		if err != nil {
			fatal("load ONDC keys", err)
		}
		fmt.Println(keys.SignRequestID(os.Args[2]))
	default:
		fatal("usage", fmt.Errorf("unknown command %q (use serve, migrate or ondc-site-verification)", cmd))
	}
}

func fatal(what string, err error) {
	slog.Error(what, "err", err)
	os.Exit(1)
}

func setupLogging(cfg *config.Config) {
	level := slog.LevelInfo
	if !cfg.IsProduction() {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewJSONHandler(os.Stdout, opts)
	if !cfg.IsProduction() {
		h = slog.NewTextHandler(os.Stdout, opts)
	}
	slog.SetDefault(slog.New(h))
}

func serve(ctx context.Context, cfg *config.Config) error {
	pool, err := db.Connect(ctx, cfg.DatabaseURL, cfg.DBPooled)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	if cfg.AutoMigrate {
		if err := migrate.Up(ctx, pool, migrations.FS); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}

	rdb, err := cache.New(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()
	if rdb.Enabled() {
		if err := rdb.Ping(ctx); err != nil {
			slog.Warn("redis unreachable; running without it", "err", err)
		}
	}

	fb, err := firebase.New(ctx, cfg.FirebaseJSON, cfg.FirebasePath)
	if err != nil {
		return fmt.Errorf("firebase: %w", err)
	}
	store, err := storage.New(storage.Settings{
		Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.S3Bucket, AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey, PublicURL: cfg.S3PublicURL, UseSSL: cfg.S3UseSSL,
	})
	if err != nil {
		return fmt.Errorf("object storage: %w", err)
	}

	hub := realtime.New(cfg.CentrifugoURL, cfg.CentrifugoAPIKey, cfg.CentrifugoSecret, cfg.AblyKey)
	mapsClient := maps.New(cfg.GoogleMapsKey, rdb)
	queue := jobs.New(pool)
	presenceStore := presence.New(rdb)
	notifier := notify.New(pool, fb, hub)

	fareSvc := fare.New(pool, rdb, mapsClient)
	couponSvc := coupons.New(pool)
	matchSvc := matching.New(pool, presenceStore, mapsClient, notifier, queue)
	rideSvc := rides.New(rides.Deps{
		Pool: pool, Cache: rdb, Fare: fareSvc, Coupons: couponSvc, Matching: matchSvc,
		Notify: notifier, Presence: presenceStore, Maps: mapsClient,
	})

	onboardingSvc := onboarding.New(pool)
	authSvc := auth.New(pool, rdb, fb, onboardingSvc)
	onboardingSvc.OnVerificationChange = authSvc.InvalidateUser

	partnerSvc := partner.New(pool, rideSvc, fareSvc, mapsClient, queue, cfg)
	availabilitySvc := availability.New(pool, rdb, mapsClient, presenceStore, notifier)

	var ondcSvc *ondc.Service
	if cfg.ONDC.Enabled {
		ondcSvc, err = ondc.New(ondc.Deps{
			Config: cfg.ONDC, AppURL: cfg.AppBaseURL, Pool: pool, Cache: rdb, Fare: fareSvc,
			Rides: rideSvc, Presence: presenceStore, Queue: queue,
		})
		if err != nil {
			return fmt.Errorf("ondc: %w", err)
		}
	}

	var logisticsSvc *logistics.Service
	if cfg.Logistics.Enabled {
		logisticsSvc, err = logistics.New(logistics.Deps{Config: cfg.Logistics, Pool: pool, Maps: mapsClient, Queue: queue,
			Notify: notifier, AppURL: cfg.AppBaseURL})
		if err != nil {
			return fmt.Errorf("logistics: %w", err)
		}
	}

	handler := server.New(server.Deps{
		Config: cfg, Pool: pool, Cache: rdb, Hub: hub, Auth: authSvc,
		Onboarding:   onboarding.NewHandler(onboardingSvc, pool, store, fb, notifier),
		Rides:        rides.NewHandler(rideSvc, fareSvc, couponSvc, rdb),
		RideService:  rideSvc,
		Availability: availabilitySvc, Notify: notifier,
		Safety:  safety.New(pool, notifier, hub, cfg.AppBaseURL),
		Partner: partnerSvc,
		Routes: routeplan.NewHandler(
			routeplan.NewParser(cfg.NvidiaBaseURL, cfg.NvidiaKey, cfg.NvidiaModel, cfg.NvidiaExtraBody),
			routeplan.NewResolver(mapsClient, rdb), mapsClient, rdb),
		Leaderboard: leaderboard.New(pool),
		Referral:    referral.New(pool),
		ONDC:        ondcSvc,
		Logistics:   logisticsSvc,
	})

	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if !cfg.RunsWorker() {
			return
		}
		runWorkers(workerCtx, pool, queue, rideSvc, availabilitySvc)
	}()

	var srv *http.Server
	serverErr := make(chan error, 1)
	if cfg.RunsAPI() {
		srv = &http.Server{
			Addr:              ":" + cfg.Port,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       65 * time.Second,
		}
		go func() {
			slog.Info("server started", "port", cfg.Port, "env", cfg.Env, "role", cfg.Role, "ondc", cfg.ONDC.Enabled)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
	case err := <-serverErr:
		return err
	}

	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if srv != nil {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Error("http shutdown", "err", err)
		}
	}
	stopWorkers()
	<-done
	rideSvc.Wait()
	return nil
}

func runWorkers(ctx context.Context, pool *db.Pool, queue *jobs.Queue, rideSvc *rides.Service, avail *availability.Service) {
	tasks := []jobs.Task{
		{Name: "sweep-stale-rides", Interval: time.Minute, Run: func(ctx context.Context) error {
			_, err := rideSvc.SweepStale(ctx)
			return err
		}},
		{Name: "cleanup-ghost-drivers", Interval: 5 * time.Minute, Run: func(ctx context.Context) error {
			_, err := avail.CleanupGhosts(ctx)
			return err
		}},
		{Name: "cleanup-location-history", Interval: 24 * time.Hour, Run: func(ctx context.Context) error {
			_, err := avail.CleanupLocationHistory(ctx)
			return err
		}},
		{Name: "prune-sessions-and-jobs", Interval: 24 * time.Hour, Run: func(ctx context.Context) error {
			if _, err := pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now()`); err != nil {
				return err
			}
			_, err := pool.Exec(ctx, `DELETE FROM jobs WHERE finished_at < now() - interval '7 days'`)
			return err
		}},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.RunScheduled(ctx, pool, tasks)
	}()
	queue.Run(ctx, 4)
	<-done
}
