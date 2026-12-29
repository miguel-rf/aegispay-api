package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/miguel-rf/aegispay-api/migrations"
	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

// TestSDKToPostgresEndToEnd exercises the full path: SDK -> HTTP Server -> PostgresStore (as least-privilege aegispay_app).
func TestSDKToPostgresEndToEnd(t *testing.T) {
	adminURL := os.Getenv("AEGISPAY_TEST_DATABASE_URL")
	if adminURL == "" {
		t.Skip("set AEGISPAY_TEST_DATABASE_URL to run SDK-to-PostgreSQL end-to-end test")
	}

	ctx := context.Background()
	adminStore, err := ledger.NewPostgresStore(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect admin postgres failed: %v", err)
	}
	defer adminStore.Close()

	if err := adminStore.ApplySchema(ctx, migrations.InitSQL); err != nil {
		t.Fatalf("apply schema failed: %v", err)
	}
	const appRole = "aegispay_app"
	const appPass = "aegispay_test_app_role_pw_2026"
	if err := adminStore.EnsureAppRole(ctx, appRole, appPass); err != nil {
		t.Fatalf("EnsureAppRole failed: %v", err)
	}

	parsed, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse admin URL failed: %v", err)
	}
	parsed.User = url.UserPassword(appRole, appPass)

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
	op1, set1, err := appStore.SeedMerchant(ctx, m1, 40_000, "EUR")
	if err != nil {
		t.Fatalf("seed m1 failed: %v", err)
	}
	_, set2, err := appStore.SeedMerchant(ctx, m2, 40_000, "EUR")
	if err != nil {
		t.Fatalf("seed m2 failed: %v", err)
	}

	tok1, _ := authenticator.IssueToken(m1, time.Hour)
	srv := httpapi.NewServer(appStore, authenticator, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client1, err := sdk.NewClient(ts.URL, tok1, ts.Client())
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}

	if err := client1.Ready(ctx); err != nil {
		t.Fatalf("ready probe failed: %v", err)
	}

	// Simulate payment posted, first response lost, and brand-new SDK client retrying with same Idempotency-Key.
	idemKey := "e2e-retry-" + uuid.NewString()
	req := sdk.CreatePaymentRequest{
		SourceAccountID:      op1,
		DestinationAccountID: set1,
		AmountCents:          9_500,
		Currency:             "EUR",
		Reference:            "e2e-invoice-42",
	}

	res1, err := client1.CreatePayment(ctx, idemKey, req)
	if err != nil {
		t.Fatalf("initial payment failed: %v", err)
	}

	clientRetry, err := sdk.NewClient(ts.URL, tok1, ts.Client())
	if err != nil {
		t.Fatalf("new retry client failed: %v", err)
	}
	res2, err := clientRetry.CreatePayment(ctx, idemKey, req)
	if err != nil {
		t.Fatalf("retry payment failed: %v", err)
	}
	if !res2.Replayed || res2.Payment.ID != res1.Payment.ID {
		t.Fatalf("expected idempotent replay of %s, got id=%s replayed=%v", res1.Payment.ID, res2.Payment.ID, res2.Replayed)
	}

	// Mutated payload with same key -> 409 Conflict.
	reqBad := req
	reqBad.AmountCents = 10_000
	_, err = clientRetry.CreatePayment(ctx, idemKey, reqBad)
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict APIError, got %v", err)
	}

	// Attempt transfer to another merchant's account -> 404 Not Found.
	_, err = clientRetry.CreatePayment(ctx, "e2e-foreign-"+uuid.NewString(), sdk.CreatePaymentRequest{
		SourceAccountID:      op1,
		DestinationAccountID: set2,
		AmountCents:          100,
		Currency:             "EUR",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found for foreign destination, got %v", err)
	}

	// Full accounting reconciliation passes.
	report, err := appStore.ReconcileLedger(ctx)
	if err != nil {
		t.Fatalf("ReconcileLedger failed: %v", err)
	}
	if !report.OK() {
		t.Fatalf("ledger reconciliation failed: %+v", report)
	}
}
