package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	migrateOnly := flag.Bool("migrate-only", false, "apply schema migrations and optional app role setup, then exit")
	issueDevToken := flag.String("issue-dev-token", "", "issue a short-lived (15m) development JWT for merchant_id to stdout and exit")
	flag.Parse()

	if strings.TrimSpace(*issueDevToken) != "" {
		jwtSecret, err := readSecret("AEGISPAY_JWT_SECRET", "AEGISPAY_JWT_SECRET_FILE")
		if err != nil {
			logger.Error("failed to read JWT signing secret", "error", err)
			os.Exit(1)
		}
		authenticator, err := auth.NewAuthenticator([]byte(jwtSecret), auth.DefaultIssuer, auth.DefaultAudience)
		if err != nil {
			logger.Error("invalid JWT signing configuration", "error", err)
			os.Exit(1)
		}
		tok, err := authenticator.IssueToken(strings.TrimSpace(*issueDevToken), 15*time.Minute)
		if err != nil {
			logger.Error("failed to issue development token", "error", err)
			os.Exit(1)
		}
		fmt.Println(tok)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if *migrateOnly {
		dbURL, err := readSecret("AEGISPAY_DATABASE_URL", "AEGISPAY_DATABASE_URL_FILE")
		if err != nil || dbURL == "" {
			logger.Error("database connection string required for --migrate-only", "error", err)
			os.Exit(1)
		}
		pgStore, err := ledger.NewPostgresStore(ctx, dbURL)
		if err != nil {
			logger.Error("failed to connect postgres for migration", "error", err)
			os.Exit(1)
		}
		defer pgStore.Close()

		if err := pgStore.ApplySchema(ctx, migrations.InitSQL); err != nil {
			logger.Error("schema migration failed", "error", err)
			os.Exit(1)
		}
		logger.Info("database schema applied")

		appUser := strings.TrimSpace(os.Getenv("AEGISPAY_APP_DB_USER"))
		if appUser != "" {
			appPass, err := readSecret("AEGISPAY_APP_DB_PASSWORD", "AEGISPAY_APP_DB_PASSWORD_FILE")
			if err != nil || appPass == "" {
				logger.Error("AEGISPAY_APP_DB_PASSWORD or *_FILE required when AEGISPAY_APP_DB_USER is set", "error", err)
				os.Exit(1)
			}
			if err := pgStore.EnsureAppRole(ctx, appUser, appPass); err != nil {
				logger.Error("failed to configure least-privilege app role", "role", appUser, "error", err)
				os.Exit(1)
			}
			logger.Info("least-privilege runtime role verified", "role", appUser)
		}
		return
	}

	listenAddr := envOrDefault("AEGISPAY_LISTEN_ADDR", ":8080")
	jwtSecret, err := readSecret("AEGISPAY_JWT_SECRET", "AEGISPAY_JWT_SECRET_FILE")
	if err != nil {
		logger.Error("failed to read JWT signing secret", "error", err)
		os.Exit(1)
	}
	authenticator, err := auth.NewAuthenticator([]byte(jwtSecret), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		logger.Error("invalid JWT signing configuration", "error", err)
		os.Exit(1)
	}

	var (
		store   ledger.Store
		cleanup func()
	)

	if *useMemory || strings.EqualFold(os.Getenv("AEGISPAY_STORE"), "memory") {
		logger.Warn("starting with in-memory store — not suitable for production")
		store = ledger.NewMemoryStore()
		cleanup = func() {}
	} else {
		dbURL, err := readSecret("AEGISPAY_DATABASE_URL", "AEGISPAY_DATABASE_URL_FILE")
		if err != nil || dbURL == "" {
			logger.Error("AEGISPAY_DATABASE_URL or AEGISPAY_DATABASE_URL_FILE is required (or pass --memory for local dev)", "error", err)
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

// readSecret prefers a mounted file path (e.g. Vault Agent Injector / Key Vault CSI) and fails explicitly
// if the configured secret file cannot be read, preventing silent misconfiguration.
func readSecret(envKey, fileEnvKey string) (string, error) {
	if path := strings.TrimSpace(os.Getenv(fileEnvKey)); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read secret file %s (%s): %w", fileEnvKey, path, err)
		}
		val := strings.TrimSpace(string(raw))
		if val == "" {
			return "", fmt.Errorf("secret file %s (%s) is empty", fileEnvKey, path)
		}
		return val, nil
	}
	return strings.TrimSpace(os.Getenv(envKey)), nil
}
