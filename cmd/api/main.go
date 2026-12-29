package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/miguel-rf/aegispay-api/migrations"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	useMemory := flag.Bool("memory", false, "run with in-memory store (development/demo only)")
	flag.Parse()

	listenAddr := envOrDefault("AEGISPAY_LISTEN_ADDR", ":8080")
	jwtSecret := readSecret("AEGISPAY_JWT_SECRET", "AEGISPAY_JWT_SECRET_FILE")
	authenticator, err := auth.NewAuthenticator([]byte(jwtSecret), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		logger.Error("invalid JWT signing configuration", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		store   ledger.Store
		cleanup func()
	)

	if *useMemory || strings.EqualFold(os.Getenv("AEGISPAY_STORE"), "memory") {
		logger.Warn("starting with in-memory store — not suitable for production")
		store = ledger.NewMemoryStore()
		cleanup = func() {}
	} else {
		dbURL := readSecret("AEGISPAY_DATABASE_URL", "AEGISPAY_DATABASE_URL_FILE")
		if dbURL == "" {
			logger.Error("AEGISPAY_DATABASE_URL or AEGISPAY_DATABASE_URL_FILE is required (or pass --memory for local dev)")
			os.Exit(1)
		}
		pgStore, err := ledger.NewPostgresStore(ctx, dbURL)
		if err != nil {
			logger.Error("failed to initialize postgres store", "error", err)
			os.Exit(1)
		}
		if strings.EqualFold(os.Getenv("AEGISPAY_AUTO_MIGRATE"), "true") {
			if err := pgStore.ApplySchema(ctx, migrations.InitSQL); err != nil {
				logger.Error("failed to apply schema migration", "error", err)
				pgStore.Close()
				os.Exit(1)
			}
			logger.Info("database schema verified")
		}
		store = pgStore
		cleanup = pgStore.Close
	}
	defer cleanup()

	if strings.EqualFold(os.Getenv("AEGISPAY_SEED_DEMO"), "true") {
		opA, setA, err := store.SeedMerchant(ctx, "merchant-demo-alpha", 100_000, "EUR")
		if err != nil {
			logger.Error("failed to seed demo merchant", "error", err)
			os.Exit(1)
		}
		logger.Info("synthetic demo merchant ready",
			"merchant_id", "merchant-demo-alpha",
			"operating_account_id", opA.String(),
			"settlement_account_id", setA.String(),
		)
		if strings.EqualFold(os.Getenv("AEGISPAY_DEV_PRINT_DEMO_TOKEN"), "true") {
			tok, err := authenticator.IssueToken("merchant-demo-alpha", 24*time.Hour)
			if err == nil {
				logger.Warn("development-only demo token issued (NEVER enable AEGISPAY_DEV_PRINT_DEMO_TOKEN in production)", "token", tok)
			}
		}
	}

	apiSrv := httpapi.NewServer(store, authenticator, logger)
	httpServer := &http.Server{
		Addr:              listenAddr,
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		logger.Info("aegispay-api listening", "addr", listenAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server terminated unexpectedly", "error", err)
			os.Exit(1)
		}
	}()

	<-stopCh
	logger.Info("shutting down gracefully")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown error", "error", err)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// readSecret prefers a file path (compatible with Vault Agent Injector / Kubernetes secret volumes)
// and falls back to an environment variable.
func readSecret(envKey, fileEnvKey string) string {
	if path := strings.TrimSpace(os.Getenv(fileEnvKey)); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return strings.TrimSpace(os.Getenv(envKey))
}
