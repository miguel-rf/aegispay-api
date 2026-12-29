package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
)

func setupTestServer(t *testing.T) (*httptest.Server, *ledger.MemoryStore, *auth.Authenticator, *bytes.Buffer) {
	t.Helper()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	store := ledger.NewMemoryStore()
	authenticator, err := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-unit-test"), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}
	srv := NewServer(store, authenticator, logger)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, store, authenticator, &logBuf
}

func TestHTTPPaymentFlowIdempotencyAndAntiBOLA(t *testing.T) {
	ts, store, authenticator, logBuf := setupTestServer(t)
	ctx := context.Background()

	opA, setA, err := store.SeedMerchant(ctx, "merchant-alpha", 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed alpha failed: %v", err)
	}
	opB, setB, err := store.SeedMerchant(ctx, "merchant-beta", 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed beta failed: %v", err)
	}

	tokA, _ := authenticator.IssueToken("merchant-alpha", time.Hour)
	tokB, _ := authenticator.IssueToken("merchant-beta", time.Hour)

	// 1. Unauthenticated request rejected with 401 + security headers + security log.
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
		wg        sync.WaitGroup
		mu        sync.Mutex
		created   int
		replayed  int
		paymentID uuid.UUID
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
	conflictResp := doAuthPost(t, ts.URL+"/v1/payments", tokA, idemKey, conflictBytes)
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", conflictResp.StatusCode)
	}

	// 4. Anti-BOLA (OWASP API1:2023): uniform 404 for foreign GET, foreign source, foreign dest, treasury, missing UUID.
	bolaGetReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/payments/"+paymentID.String(), nil)
	bolaGetReq.Header.Set("Authorization", "Bearer "+tokB)
	bolaGetResp, err := http.DefaultClient.Do(bolaGetReq)
	if err != nil {
		t.Fatalf("BOLA GET failed: %v", err)
	}
	bolaGetResp.Body.Close()
	if bolaGetResp.StatusCode != http.StatusNotFound {
		t.Fatalf("BOLA failed: expected 404 Not Found, got %d", bolaGetResp.StatusCode)
	}

	unauthorizedPairs := []struct {
		name string
		src  uuid.UUID
		dst  uuid.UUID
	}{
		{"foreign_source", opA, setB},
		{"foreign_destination", opB, setA},
		{"system_treasury_destination", opB, ledger.TreasuryAccountID("EUR")},
		{"nonexistent_destination", opB, uuid.New()},
	}
	for _, tc := range unauthorizedPairs {
		body, _ := json.Marshal(ledger.CreatePaymentRequest{
			SourceAccountID:      tc.src,
			DestinationAccountID: tc.dst,
			AmountCents:          100,
			Currency:             "EUR",
		})
		r := doAuthPost(t, ts.URL+"/v1/payments", tokB, "unauth-"+tc.name+"-"+uuid.NewString(), body)
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: expected 404 Not Found, got %d", tc.name, r.StatusCode)
		}
	}

	// 5. UTF-8 reference boundaries: 128 runes ending in 'é' (129 bytes) -> 201; 129 runes -> 400.
	validRefBody, _ := json.Marshal(ledger.CreatePaymentRequest{
		SourceAccountID:      opB,
		DestinationAccountID: setB,
		AmountCents:          100,
		Currency:             "EUR",
		Reference:            strings.Repeat("a", 127) + "é",
	})
	rValid := doAuthPost(t, ts.URL+"/v1/payments", tokB, "utf8-ok-"+uuid.NewString(), validRefBody)
	rValid.Body.Close()
	if rValid.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for 128-rune UTF-8 reference, got %d", rValid.StatusCode)
	}

	tooLongRefBody, _ := json.Marshal(ledger.CreatePaymentRequest{
		SourceAccountID:      opB,
		DestinationAccountID: setB,
		AmountCents:          100,
		Currency:             "EUR",
		Reference:            strings.Repeat("a", 128) + "é",
	})
	rLong := doAuthPost(t, ts.URL+"/v1/payments", tokB, "utf8-long-"+uuid.NewString(), tooLongRefBody)
	rLong.Body.Close()
	if rLong.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for 129-rune reference, got %d", rLong.StatusCode)
	}

	// 6. Unknown JSON fields rejected (mass-assignment defense) and oversized payload -> 413.
	badJSON := []byte(`{"source_account_id":"` + opA.String() + `","destination_account_id":"` + setA.String() + `","amount_cents":100,"currency":"EUR","merchant_id":"spoofed"}`)
	badResp := doAuthPost(t, ts.URL+"/v1/payments", tokA, "bad-json-"+uuid.NewString(), badJSON)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown JSON field, got %d", badResp.StatusCode)
	}

	oversized := append(append([]byte(`{"reference":"`), bytes.Repeat([]byte("a"), MaxRequestBodyBytes+10)...), []byte(`"}`)...)
	overResp := doAuthPost(t, ts.URL+"/v1/payments", tokA, "oversized-"+uuid.NewString(), oversized)
	overResp.Body.Close()
	if overResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Payload Too Large, got %d", overResp.StatusCode)
	}

	// 7. Pagination on GET /v1/audit-events.
	auditReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=1&offset=0", nil)
	auditReq.Header.Set("Authorization", "Bearer "+tokA)
	auditResp, err := http.DefaultClient.Do(auditReq)
	if err != nil {
		t.Fatalf("GET /v1/audit-events failed: %v", err)
	}
	var auditPayload struct {
		AuditEvents []ledger.AuditEvent `json:"audit_events"`
		Limit       int                 `json:"limit"`
		Offset      int                 `json:"offset"`
	}
	if err := json.NewDecoder(auditResp.Body).Decode(&auditPayload); err != nil {
		t.Fatalf("decode audit events failed: %v", err)
	}
	auditResp.Body.Close()
	if auditResp.StatusCode != http.StatusOK || len(auditPayload.AuditEvents) != 1 || auditPayload.Limit != 1 {
		t.Fatalf("expected 1 paginated audit event, got status=%d len=%d limit=%d", auditResp.StatusCode, len(auditPayload.AuditEvents), auditPayload.Limit)
	}

	// 8. Verify structured security logs recorded 401, 404/BOLA, and 409 without leaking raw tokens.
	logs := logBuf.String()
	for _, marker := range []string{"security.auth_failed", "security.access_not_found_or_denied", "security.idempotency_conflict"} {
		if !strings.Contains(logs, marker) {
			t.Fatalf("expected security log event %q, logs were:\n%s", marker, logs)
		}
	}
	if strings.Contains(logs, tokA) || strings.Contains(logs, tokB) {
		t.Fatal("security log leaked raw Bearer JWT token")
	}
}

func doAuthPost(t *testing.T, url, token, idemKey string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderIdempotencyKey, idemKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	return resp
}
