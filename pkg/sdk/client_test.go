package sdk_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

func TestSDKEnforcesHTTPSOutsideLoopback(t *testing.T) {
	if _, err := sdk.NewClient("http://api.aegispay.example", "tok", nil); !errors.Is(err, sdk.ErrInsecureTransport) {
		t.Fatalf("expected ErrInsecureTransport for remote http:// URL, got %v", err)
	}
	if _, err := sdk.NewClient("https://api.aegispay.example", "tok", nil); err != nil {
		t.Fatalf("expected https:// URL to be accepted, got %v", err)
	}
	for _, localURL := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := sdk.NewClient(localURL, "tok", nil); err != nil {
			t.Fatalf("expected loopback URL %s to be accepted, got %v", localURL, err)
		}
	}
}

func TestSDKPaymentLifecycle(t *testing.T) {
	store := ledger.NewMemoryStore()
	authenticator, err := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-sdk-test"), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}

	ctx := context.Background()
	opID, setID, err := store.SeedMerchant(ctx, "merchant-sdk", 25_000, "EUR")
	if err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	tok, err := authenticator.IssueToken("merchant-sdk", time.Hour)
	if err != nil {
		t.Fatalf("issue token failed: %v", err)
	}

	srv := httpapi.NewServer(store, authenticator, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client, err := sdk.NewClient(ts.URL, tok, ts.Client())
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}

	if err := client.Health(ctx); err != nil {
		t.Fatalf("health check failed: %v", err)
	}
	if err := client.Ready(ctx); err != nil {
		t.Fatalf("ready check failed: %v", err)
	}

	accounts, err := client.ListAccounts(ctx)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("expected 2 accounts, got len=%d err=%v", len(accounts), err)
	}

	idemKey := "sdk-idem-" + uuid.NewString()
	req := sdk.CreatePaymentRequest{
		SourceAccountID:      opID,
		DestinationAccountID: setID,
		AmountCents:          5_000,
		Currency:             "EUR",
		Reference:            "cli-order-1",
	}

	first, err := client.CreatePayment(ctx, idemKey, req)
	if err != nil {
		t.Fatalf("first CreatePayment failed: %v", err)
	}
	if first.Replayed {
		t.Fatal("expected first payment not to be marked replayed")
	}

	second, err := client.CreatePayment(ctx, idemKey, req)
	if err != nil {
		t.Fatalf("replayed CreatePayment failed: %v", err)
	}
	if !second.Replayed || second.Payment.ID != first.Payment.ID {
		t.Fatalf("expected idempotent replay of %s, got id=%s replayed=%v", first.Payment.ID, second.Payment.ID, second.Replayed)
	}

	fetched, err := client.GetPayment(ctx, first.Payment.ID)
	if err != nil || fetched.AmountCents != 5_000 {
		t.Fatalf("GetPayment failed: %v", err)
	}
}
