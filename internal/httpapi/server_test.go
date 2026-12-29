package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/google/uuid"
)

func setupTestServer(t *testing.T) (*httptest.Server, *ledger.MemoryStore, *auth.Authenticator) {
	t.Helper()
	store := ledger.NewMemoryStore()
	authenticator, err := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-unit-test"), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}
	srv := NewServer(store, authenticator, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, store, authenticator
}

func TestHTTPPaymentFlowIdempotencyAndAntiBOLA(t *testing.T) {
	ts, store, authenticator := setupTestServer(t)
	ctx := context.Background()

	opA, setA, err := store.SeedMerchant(ctx, "merchant-alpha", 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed alpha failed: %v", err)
	}
	_, _, err = store.SeedMerchant(ctx, "merchant-beta", 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed beta failed: %v", err)
	}

	tokA, _ := authenticator.IssueToken("merchant-alpha", time.Hour)
	tokB, _ := authenticator.IssueToken("merchant-beta", time.Hour)

	// 1. Unauthenticated request rejected with 401 + security headers.
	resp, err := http.Get(ts.URL + "/v1/accounts")
	if err != nil {
		t.Fatalf("GET /v1/accounts failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected nosniff security header")
	}

	// 2. Concurrent HTTP retries with the same Idempotency-Key charge exactly once.
	payloadBytes, _ := json.Marshal(ledger.CreatePaymentRequest{
		SourceAccountID:      opA,
		DestinationAccountID: setA,
		AmountCents:          7_500,
		Currency:             "EUR",
		Reference:            "inv-99",
	})

	const workers = 10
	idemKey := "http-idem-" + uuid.NewString()
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		created     int
		replayed    int
		paymentID   uuid.UUID
	)

	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/payments", bytes.NewReader(payloadBytes))
			req.Header.Set("Authorization", "Bearer "+tokA)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(HeaderIdempotencyKey, idemKey)

			r, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("POST /v1/payments failed: %v", err)
				return
			}
			defer r.Body.Close()

			var p ledger.Payment
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				t.Errorf("decode payment failed: %v", err)
				return
			}

			mu.Lock()
			defer mu.Unlock()
			if paymentID == uuid.Nil {
				paymentID = p.ID
			} else if paymentID != p.ID {
				t.Errorf("expected identical payment ID across retries, got %s vs %s", paymentID, p.ID)
			}
			switch r.StatusCode {
			case http.StatusCreated:
				created++
			case http.StatusOK:
				if r.Header.Get(HeaderIdempotentReplay) != "true" {
					t.Errorf("expected Idempotent-Replayed header on 200 response")
				}
				replayed++
			default:
				t.Errorf("unexpected status code %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()

	if created != 1 || replayed != workers-1 {
		t.Fatalf("expected 1 created and %d replayed, got created=%d replayed=%d", workers-1, created, replayed)
	}

	// 3. Reusing the same Idempotency-Key with a different amount returns 409 Conflict.
	conflictBytes, _ := json.Marshal(ledger.CreatePaymentRequest{
		SourceAccountID:      opA,
		DestinationAccountID: setA,
		AmountCents:          9_999,
		Currency:             "EUR",
		Reference:            "inv-99",
	})
	conflictReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/payments", bytes.NewReader(conflictBytes))
	conflictReq.Header.Set("Authorization", "Bearer "+tokA)
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictReq.Header.Set(HeaderIdempotencyKey, idemKey)
	conflictResp, err := http.DefaultClient.Do(conflictReq)
	if err != nil {
		t.Fatalf("conflict request failed: %v", err)
	}
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", conflictResp.StatusCode)
	}

	// 4. Anti-BOLA (OWASP API1:2023): merchant-beta cannot view merchant-alpha's payment.
	bolaReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/payments/"+paymentID.String(), nil)
	bolaReq.Header.Set("Authorization", "Bearer "+tokB)
	bolaResp, err := http.DefaultClient.Do(bolaReq)
	if err != nil {
		t.Fatalf("BOLA GET failed: %v", err)
	}
	bolaResp.Body.Close()
	if bolaResp.StatusCode != http.StatusNotFound {
		t.Fatalf("BOLA failed: expected 404 Not Found for cross-merchant access, got %d", bolaResp.StatusCode)
	}

	// 5. Unknown JSON fields rejected (mass-assignment defense).
	badJSON := []byte(`{"source_account_id":"` + opA.String() + `","destination_account_id":"` + setA.String() + `","amount_cents":100,"currency":"EUR","merchant_id":"spoofed"}`)
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/payments", bytes.NewReader(badJSON))
	badReq.Header.Set("Authorization", "Bearer "+tokA)
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set(HeaderIdempotencyKey, "bad-json-"+uuid.NewString())
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("bad JSON request failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown JSON field, got %d", badResp.StatusCode)
	}
}
