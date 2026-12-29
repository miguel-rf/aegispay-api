package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

func TestSDKEnforcesHTTPSURLHygieneAndBlocksRedirects(t *testing.T) {
	if _, err := sdk.NewClient("http://api.aegispay.example", "tok", nil); !errors.Is(err, sdk.ErrInsecureTransport) {
		t.Fatalf("expected ErrInsecureTransport for remote http:// URL, got %v", err)
	}
	for _, bad := range []string{
		"https://user:pass@api.aegispay.example",
		"https://api.aegispay.example?debug=1",
		"https://api.aegispay.example#frag",
	} {
		if _, err := sdk.NewClient(bad, "tok", nil); err == nil {
			t.Fatalf("expected baseURL %q to be rejected", bad)
		}
	}
	if _, err := sdk.NewClient("https://api.aegispay.example", "tok", nil); err != nil {
		t.Fatalf("expected https:// URL to be accepted, got %v", err)
	}
	for _, localURL := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := sdk.NewClient(localURL, "tok", nil); err != nil {
			t.Fatalf("expected loopback URL %s to be accepted, got %v", localURL, err)
		}
	}

	// Verify redirects are blocked and target server NEVER receives the Bearer token or payment body.
	var secondServerHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondServerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	callerClient := &http.Client{Timeout: 5 * time.Second}
	client, err := sdk.NewClient(redirectSrv.URL, "secret-token-must-not-redirect", callerClient)
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}
	if callerClient.CheckRedirect != nil {
		t.Fatal("sdk.NewClient mutated caller's *http.Client")
	}

	_, err = client.CreatePayment(context.Background(), "redir-key", sdk.CreatePaymentRequest{
		SourceAccountID:      uuid.New(),
		DestinationAccountID: uuid.New(),
		AmountCents:          100,
		Currency:             "EUR",
	})
	if !errors.Is(err, sdk.ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked, got %v", err)
	}
	if secondServerHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits; expected 0", secondServerHits.Load())
	}
}

func TestSDKRejectsIncompleteEmptyPaymentJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	client, err := sdk.NewClient(ts.URL, "tok", ts.Client())
	if err != nil {
		t.Fatalf("new client failed: %v", err)
	}
	_, err = client.CreatePayment(context.Background(), "empty-json", sdk.CreatePaymentRequest{
		SourceAccountID:      uuid.New(),
		DestinationAccountID: uuid.New(),
		AmountCents:          100,
		Currency:             "EUR",
	})
	if !errors.Is(err, sdk.ErrIncompleteResponse) {
		t.Fatalf("expected ErrIncompleteResponse on empty 200 {}, got %v", err)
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
