package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/miguel-rf/aegispay-api/migrations"
	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

// TestSDKToPostgresEndToEnd exercises the full path:
// SDK -> HTTP Server (with simulated 504 dropped response after commit) -> PostgresStore (as least-privilege aegispay_test_app).
func TestSDKToPostgresEndToEnd(t *testing.T) {
	adminURL := os.Getenv("AEGISPAY_TEST_DATABASE_URL")
	if adminURL == "" {
		t.Skip("set AEGISPAY_TEST_DATABASE_URL pointing to a *_test database to run SDK-to-PostgreSQL E2E test")
	}
	parsed, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("invalid AEGISPAY_TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(parsed.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to run E2E test against non-test database %q (must end with '_test')", dbName)
	}

	ctx := context.Background()
	adminStore, err := ledger.NewPostgresStore(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect admin postgres failed: %v", err)
	}
	defer adminStore.Close()

	if err := adminStore.ApplyMigrations(ctx, migrations.All()); err != nil {
		t.Fatalf("ApplyMigrations failed: %v", err)
	}
	const testAppRole = "aegispay_test_app"
	testAppPass := "e2e_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := adminStore.EnsureAppRole(ctx, testAppRole, testAppPass); err != nil {
		t.Fatalf("EnsureAppRole failed: %v", err)
	}

	parsed.User = url.UserPassword(testAppRole, testAppPass)
	appStore, err := ledger.NewPostgresStore(ctx, parsed.String())
	if err != nil {
		t.Fatalf("connect app postgres failed: %v", err)
	}
	defer appStore.Close()

	authenticator, err := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-e2e-test"), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}

	m1 := "e2e-m1-" + uuid.NewString()[:8]
	m2 := "e2e-m2-" + uuid.NewString()[:8]
	op1, set1, err := adminStore.SeedMerchant(ctx, m1, 40_000, "EUR")
	if err != nil {
		t.Fatalf("seed m1 failed: %v", err)
	}
	_, set2, err := adminStore.SeedMerchant(ctx, m2, 40_000, "EUR")
	if err != nil {
		t.Fatalf("seed m2 failed: %v", err)
	}

	tok1, _ := authenticator.IssueToken(m1, time.Hour)
	srv := httpapi.NewServer(appStore, authenticator, nil)

	// Proxy that allows the first POST /v1/payments to commit in PostgreSQL, then drops the response with 504 Gateway Timeout.
	var droppedOnce atomic.Bool
	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/payments" && droppedOnce.CompareAndSwap(false, true) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, r)
			if rec.Code != http.StatusCreated {
				t.Errorf("expected inner payment to commit with 201 before simulated 504 drop, got %d", rec.Code)
			}
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"error":"gateway_timeout","message":"upstream timed out after commit"}`))
			return
		}
		srv.Handler().ServeHTTP(w, r)
	})

	ts := httptest.NewServer(proxyHandler)
	defer ts.Close()

	client1, err := sdk.NewClient(ts.URL, tok1, ts.Client())
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}
	if err := client1.Ready(ctx); err != nil {
		t.Fatalf("ready probe failed: %v", err)
	}

	idemKey := "e2e-504-retry-" + uuid.NewString()
	req := sdk.CreatePaymentRequest{
		SourceAccountID:      op1,
		DestinationAccountID: set1,
		AmountCents:          9_500,
		Currency:             "EUR",
		Reference:            "e2e-invoice-42",
	}

	// 1. First call commits in PG17, but client receives 504 (uncertain outcome, NOT a definitive rejection).
	_, err = client1.CreatePayment(ctx, idemKey, req)
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusGatewayTimeout || apiErr.IsDefinitiveRejection() {
		t.Fatalf("expected non-definitive 504 APIError, got %v", err)
	}

	// 2. Brand-new client retries with exact same Idempotency-Key -> recovers original posted payment without double charge.
	clientRetry, err := sdk.NewClient(ts.URL, tok1, ts.Client())
	if err != nil {
		t.Fatalf("new retry client failed: %v", err)
	}
	res2, err := clientRetry.CreatePayment(ctx, idemKey, req)
	if err != nil {
		t.Fatalf("retry payment failed: %v", err)
	}
	if !res2.Replayed || res2.Payment.ID == uuid.Nil {
		t.Fatalf("expected idempotent replay with valid ID after 504 drop, got %+v", res2)
	}

	// Verify merchant balance changed exactly once (40_000 - 9_500 = 30_500).
	accounts, err := clientRetry.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts failed: %v", err)
	}
	for _, a := range accounts {
		if a.ID == op1 && a.BalanceCents != 30_500 {
			t.Fatalf("expected operating balance 30500 after 504 retry, got %d", a.BalanceCents)
		}
		if a.ID == set1 && a.BalanceCents != 9_500 {
			t.Fatalf("expected settlement balance 9500 after 504 retry, got %d", a.BalanceCents)
		}
	}

	// 3. Mutated payload with same key -> 409 Conflict (definitive rejection).
	reqBad := req
	reqBad.AmountCents = 10_000
	_, err = clientRetry.CreatePayment(ctx, idemKey, reqBad)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || !apiErr.IsDefinitiveRejection() {
		t.Fatalf("expected definitive 409 Conflict APIError, got %v", err)
	}

	// 4. Foreign destination -> 404 Not Found.
	_, err = clientRetry.CreatePayment(ctx, "e2e-foreign-"+uuid.NewString(), sdk.CreatePaymentRequest{
		SourceAccountID:      op1,
		DestinationAccountID: set2,
		AmountCents:          100,
		Currency:             "EUR",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found for foreign destination, got %v", err)
	}

	// 5. Full snapshot accounting & audit reconciliation passes.
	report, err := appStore.ReconcileLedger(ctx)
	if err != nil {
		t.Fatalf("ReconcileLedger failed: %v", err)
	}
	if !report.OK() {
		t.Fatalf("ledger reconciliation failed: %+v", report)
	}
}
