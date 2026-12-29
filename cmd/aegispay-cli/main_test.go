package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/httpapi"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
)

func TestCLIPayExitCodesFor504Retry409AndUsage(t *testing.T) {
	store := ledger.NewMemoryStore()
	authenticator, err := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-cli-test"), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}
	opID, setID, err := store.SeedMerchant(context.Background(), "merchant-cli", 20_000, "EUR")
	if err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	tok, _ := authenticator.IssueToken("merchant-cli", time.Hour)
	srv := httpapi.NewServer(store, authenticator, nil)

	var dropFirst atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/payments" && dropFirst.CompareAndSwap(false, true) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, r)
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"error":"gateway_timeout","message":"simulated 504 after commit"}`))
			return
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	t.Setenv("AEGISPAY_TOKEN", tok)

	// Missing --idempotency-key -> exit 2 (usage).
	code := run([]string{"pay", "--url", ts.URL, "--from", opID.String(), "--to", setID.String(), "--amount", "1000"})
	if code != exitUsage {
		t.Fatalf("expected exitUsage (%d) when --idempotency-key missing, got %d", exitUsage, code)
	}

	idemKey := "cli-504-" + uuid.NewString()

	// 504 after server commit -> exit 3 (UNCERTAIN, NOT 1 rejected!).
	code = run([]string{"pay", "--url", ts.URL, "--from", opID.String(), "--to", setID.String(), "--amount", "1000", "--idempotency-key", idemKey})
	if code != exitUncertain {
		t.Fatalf("expected exitUncertain (%d) on 504, got %d", exitUncertain, code)
	}

	// Retry with same --idempotency-key -> exit 0 (idempotent replay, single charge).
	code = run([]string{"pay", "--url", ts.URL, "--from", opID.String(), "--to", setID.String(), "--amount", "1000", "--idempotency-key", idemKey})
	if code != exitOK {
		t.Fatalf("expected exitOK (%d) on idempotent retry, got %d", exitOK, code)
	}

	// Reusing same key with different amount -> 409 -> exit 1 (definitive rejection).
	code = run([]string{"pay", "--url", ts.URL, "--from", opID.String(), "--to", setID.String(), "--amount", "2000", "--idempotency-key", idemKey})
	if code != exitRejected {
		t.Fatalf("expected exitRejected (%d) on 409 conflict, got %d", exitRejected, code)
	}

	// Insufficient funds -> 422 -> exit 1 (definitive rejection).
	code = run([]string{"pay", "--url", ts.URL, "--from", opID.String(), "--to", setID.String(), "--amount", "999999", "--idempotency-key", "cli-nsf-" + uuid.NewString()})
	if code != exitRejected {
		t.Fatalf("expected exitRejected (%d) on 422 insufficient funds, got %d", exitRejected, code)
	}
}
