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
	"github.com/jackc/pgx/v5/pgconn"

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

	// 2. Concurrent HTTP retries (within per-merchant slot limit) charge exactly once.
	payloadBytes, _ := json.Marshal(ledger.CreatePaymentRequest{
		SourceAccountID:      opA,
		DestinationAccountID: setA,
		AmountCents:          7_500,
		Currency:             "EUR",
		Reference:            "inv-99",
	})

	const workers = 4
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
			r := doAuthPost(t, ts.URL+"/v1/payments", tokA, idemKey, payloadBytes)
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

	// Malformed UUID -> 400 Bad Request.
	badIDReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/payments/not-a-uuid", nil)
	badIDReq.Header.Set("Authorization", "Bearer "+tokB)
	badIDResp, err := http.DefaultClient.Do(badIDReq)
	if err != nil {
		t.Fatalf("malformed ID GET failed: %v", err)
	}
	badIDResp.Body.Close()
	if badIDResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid UUID, got %d", badIDResp.StatusCode)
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

	// 5. UTF-8 reference boundaries + NUL control character rejection.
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

	nulRefBody := []byte(`{"source_account_id":"` + opB.String() + `","destination_account_id":"` + setB.String() + `","amount_cents":100,"currency":"EUR","reference":"bad\u0000nul"}`)
	rNul := doAuthPost(t, ts.URL+"/v1/payments", tokB, "nul-ref-"+uuid.NewString(), nulRefBody)
	rNul.Body.Close()
	if rNul.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for NUL control character in reference, got %d", rNul.StatusCode)
	}

	// 6. Unknown JSON fields -> 400 and oversized payload -> 413.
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

	// 7. Pagination bounds: limit=1 succeeds, limit=201 rejected with 400 (matches OpenAPI).
	auditReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=1&offset=0", nil)
	auditReq.Header.Set("Authorization", "Bearer "+tokA)
	auditResp, err := http.DefaultClient.Do(auditReq)
	if err != nil {
		t.Fatalf("GET /v1/audit-events failed: %v", err)
	}
	auditResp.Body.Close()
	if auditResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for limit=1, got %d", auditResp.StatusCode)
	}

	overLimitReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=201", nil)
	overLimitReq.Header.Set("Authorization", "Bearer "+tokA)
	overLimitResp, err := http.DefaultClient.Do(overLimitReq)
	if err != nil {
		t.Fatalf("GET /v1/audit-events?limit=201 failed: %v", err)
	}
	overLimitResp.Body.Close()
	if overLimitResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for limit=201, got %d", overLimitResp.StatusCode)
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

type stubContentionStore struct {
	ledger.Store
	blockMerchant string
	blockWrites   bool
	blockReads    bool
	enteredCh     chan struct{}
	releaseCh     chan struct{}
	forcedErr     error
}

func (s *stubContentionStore) CreatePayment(ctx context.Context, merchantID, idemKey string, req ledger.CreatePaymentRequest) (*ledger.PaymentResult, error) {
	if s.forcedErr != nil {
		return nil, s.forcedErr
	}
	if s.blockWrites && merchantID == s.blockMerchant {
		s.enteredCh <- struct{}{}
		<-s.releaseCh
	}
	return s.Store.CreatePayment(ctx, merchantID, idemKey, req)
}

func (s *stubContentionStore) ListAuditEvents(ctx context.Context, merchantID string, limit, offset int) ([]ledger.AuditEvent, error) {
	if s.forcedErr != nil {
		return nil, s.forcedErr
	}
	if s.blockReads && merchantID == s.blockMerchant {
		s.enteredCh <- struct{}{}
		<-s.releaseCh
	}
	return s.Store.ListAuditEvents(ctx, merchantID, limit, offset)
}

func TestPerMerchantFairnessLimiterAnd503Contention(t *testing.T) {
	base := ledger.NewMemoryStore()
	ctx := context.Background()
	opA, setA, _ := base.SeedMerchant(ctx, "noisy-merchant", 100_000, "EUR")
	opB, setB, _ := base.SeedMerchant(ctx, "quiet-merchant", 100_000, "EUR")

	authenticator, _ := auth.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef-fairness"), auth.DefaultIssuer, auth.DefaultAudience)
	tokA, _ := authenticator.IssueToken("noisy-merchant", time.Hour)
	tokB, _ := authenticator.IssueToken("quiet-merchant", time.Hour)

	stub := &stubContentionStore{
		Store:         base,
		blockMerchant: "noisy-merchant",
		blockWrites:   true,
		enteredCh:     make(chan struct{}, 2),
		releaseCh:     make(chan struct{}),
	}
	srv := NewServer(stub, authenticator, nil)
	srv.SetMaxConcurrentPerMerchant(1)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	bodyA, _ := json.Marshal(ledger.CreatePaymentRequest{SourceAccountID: opA, DestinationAccountID: setA, AmountCents: 100, Currency: "EUR"})
	bodyB, _ := json.Marshal(ledger.CreatePaymentRequest{SourceAccountID: opB, DestinationAccountID: setB, AmountCents: 100, Currency: "EUR"})

	// Hold noisy-merchant's single write slot in flight.
	doneA := make(chan int, 1)
	go func() {
		r := doAuthPost(t, ts.URL+"/v1/payments", tokA, "slow-a", bodyA)
		r.Body.Close()
		doneA <- r.StatusCode
	}()
	<-stub.enteredCh

	// Second concurrent write from noisy-merchant gets 429 + Retry-After.
	r429 := doAuthPost(t, ts.URL+"/v1/payments", tokA, "burst-a", bodyA)
	r429.Body.Close()
	if r429.StatusCode != http.StatusTooManyRequests || r429.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After for noisy merchant, got status=%d retry-after=%q", r429.StatusCode, r429.Header.Get("Retry-After"))
	}

	// Noisy merchant's own read bucket remains isolated and succeeds with 200.
	reqOwnRead, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/accounts", nil)
	reqOwnRead.Header.Set("Authorization", "Bearer "+tokA)
	rOwnRead, err := http.DefaultClient.Do(reqOwnRead)
	if err != nil || rOwnRead.StatusCode != http.StatusOK {
		t.Fatalf("expected noisy merchant read bucket to stay available during write saturation, got err=%v", err)
	}
	rOwnRead.Body.Close()

	// Meanwhile quiet-merchant and /readyz remain completely unaffected.
	rB := doAuthPost(t, ts.URL+"/v1/payments", tokB, "quiet-b", bodyB)
	rB.Body.Close()
	if rB.StatusCode != http.StatusCreated {
		t.Fatalf("expected quiet merchant to succeed with 201, got %d", rB.StatusCode)
	}
	rReady, err := http.Get(ts.URL + "/readyz")
	if err != nil || rReady.StatusCode != http.StatusOK {
		t.Fatalf("expected /readyz 200 while noisy merchant is saturated, got err=%v", err)
	}
	rReady.Body.Close()

	close(stub.releaseCh)
	if code := <-doneA; code != http.StatusCreated {
		t.Fatalf("expected first noisy-merchant payment to finish with 201, got %d", code)
	}

	// Verify read endpoints use an independent per-merchant read bucket (read bursts cannot starve writes).
	stub.blockWrites = false
	stub.blockReads = true
	stub.releaseCh = make(chan struct{})
	doneReadA := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=200&offset=0", nil)
		req.Header.Set("Authorization", "Bearer "+tokA)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			doneReadA <- 0
			return
		}
		r.Body.Close()
		doneReadA <- r.StatusCode
	}()
	<-stub.enteredCh

	// Second concurrent read from noisy-merchant gets 429 + Retry-After.
	reqRead429, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=50", nil)
	reqRead429.Header.Set("Authorization", "Bearer "+tokA)
	rRead429, err := http.DefaultClient.Do(reqRead429)
	if err != nil {
		t.Fatalf("concurrent read failed: %v", err)
	}
	rRead429.Body.Close()
	if rRead429.StatusCode != http.StatusTooManyRequests || rRead429.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After for noisy merchant concurrent read, got status=%d retry-after=%q", rRead429.StatusCode, rRead429.Header.Get("Retry-After"))
	}

	// Noisy merchant's own write bucket remains unblocked during read flood (201 Created).
	rOwnWrite := doAuthPost(t, ts.URL+"/v1/payments", tokA, "write-during-read-flood", bodyA)
	rOwnWrite.Body.Close()
	if rOwnWrite.StatusCode != http.StatusCreated {
		t.Fatalf("expected noisy merchant payment to succeed with 201 while read bucket is saturated, got %d", rOwnWrite.StatusCode)
	}

	// Quiet merchant read and /readyz remain completely unaffected while noisy merchant floods reads.
	reqReadB, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/audit-events?limit=50", nil)
	reqReadB.Header.Set("Authorization", "Bearer "+tokB)
	rReadB, err := http.DefaultClient.Do(reqReadB)
	if err != nil || rReadB.StatusCode != http.StatusOK {
		t.Fatalf("expected quiet merchant read 200, got err=%v", err)
	}
	rReadB.Body.Close()
	rReady2, err := http.Get(ts.URL + "/readyz")
	if err != nil || rReady2.StatusCode != http.StatusOK {
		t.Fatalf("expected /readyz 200 during read flood, got err=%v", err)
	}
	rReady2.Body.Close()

	close(stub.releaseCh)
	if code := <-doneReadA; code != http.StatusOK {
		t.Fatalf("expected first noisy-merchant read to finish with 200, got %d", code)
	}

	// Verify PostgreSQL lock_timeout (55P03) maps to 503 Service Unavailable with Retry-After.
	stub.forcedErr = &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	r503 := doAuthPost(t, ts.URL+"/v1/payments", tokB, "lock-503", bodyB)
	r503.Body.Close()
	if r503.StatusCode != http.StatusServiceUnavailable || r503.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 503 with Retry-After on lock_timeout, got status=%d retry-after=%q", r503.StatusCode, r503.Header.Get("Retry-After"))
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
