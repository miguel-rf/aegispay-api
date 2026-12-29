package ledger

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// runLedgerContractSuite verifies all security, concurrency, idempotency, and double-entry invariants
// against any Store implementation (both MemoryStore and PostgresStore).
func runLedgerContractSuite(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()

	merchantA := "merchant-a-" + uuid.NewString()[:8]
	merchantB := "merchant-b-" + uuid.NewString()[:8]

	opA, setA, err := store.SeedMerchant(ctx, merchantA, 100_000, "EUR")
	if err != nil {
		t.Fatalf("seed merchant A failed: %v", err)
	}
	opB, _, err := store.SeedMerchant(ctx, merchantB, 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed merchant B failed: %v", err)
	}

	t.Run("ConcurrentIdempotentRetriesChargeOnce", func(t *testing.T) {
		const workers = 20
		idemKey := "pay-retry-" + uuid.NewString()
		req := CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          12_500, // 125.00 EUR
			Currency:             "EUR",
			Reference:            "order-1001",
		}

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			paymentID uuid.UUID
			created   int
			replayed  int
		)

		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				res, err := store.CreatePayment(ctx, merchantA, idemKey, req)
				if err != nil {
					t.Errorf("concurrent CreatePayment failed: %v", err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if paymentID == uuid.Nil {
					paymentID = res.Payment.ID
				} else if paymentID != res.Payment.ID {
					t.Errorf("idempotency violation: got distinct payment IDs %s and %s", paymentID, res.Payment.ID)
				}
				if res.Replayed {
					replayed++
				} else {
					created++
				}
			}()
		}
		wg.Wait()

		if created != 1 {
			t.Fatalf("expected exactly 1 original posting, got %d (replayed=%d)", created, replayed)
		}
		if replayed != workers-1 {
			t.Fatalf("expected %d replayed responses, got %d", workers-1, replayed)
		}

		accounts, err := store.ListAccounts(ctx, merchantA)
		if err != nil {
			t.Fatalf("ListAccounts failed: %v", err)
		}
		var opBal, setBal int64
		for _, a := range accounts {
			if a.ID == opA {
				opBal = a.BalanceCents
			}
			if a.ID == setA {
				setBal = a.BalanceCents
			}
		}
		if opBal != 87_500 || setBal != 12_500 {
			t.Fatalf("unexpected balances after single 125.00 EUR charge: operating=%d settlement=%d", opBal, setBal)
		}
	})

	t.Run("IdempotencyKeyConflictRejected", func(t *testing.T) {
		idemKey := "pay-conflict-" + uuid.NewString()
		req1 := CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          1_000,
			Currency:             "EUR",
			Reference:            "order-2001",
		}
		if _, err := store.CreatePayment(ctx, merchantA, idemKey, req1); err != nil {
			t.Fatalf("first payment failed: %v", err)
		}

		reqDifferentAmount := req1
		reqDifferentAmount.AmountCents = 2_000
		_, err := store.CreatePayment(ctx, merchantA, idemKey, reqDifferentAmount)
		if !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
		}
	})

	t.Run("AntiBOLAEnforcedAcrossMerchants", func(t *testing.T) {
		// Merchant A creates a valid payment.
		res, err := store.CreatePayment(ctx, merchantA, "bola-test-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          500,
			Currency:             "EUR",
			Reference:            "private-order",
		})
		if err != nil {
			t.Fatalf("setup payment failed: %v", err)
		}

		// Merchant B attempts to read Merchant A's payment (OWASP API1:2023).
		if _, err := store.GetPayment(ctx, merchantB, res.Payment.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("BOLA vulnerability: merchant B read merchant A payment, got err=%v", err)
		}

		// Merchant B attempts to debit Merchant A's operating account.
		_, err = store.CreatePayment(ctx, merchantB, "bola-debit-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: opB,
			AmountCents:          100,
			Currency:             "EUR",
			Reference:            "unauthorized-debit",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("BOLA vulnerability: merchant B debited merchant A account, got err=%v", err)
		}
	})

	t.Run("RejectsInsufficientFundsAndInvalidAmounts", func(t *testing.T) {
		_, err := store.CreatePayment(ctx, merchantB, "overdraft-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setA,
			AmountCents:          999_999,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("expected ErrInsufficientFunds, got %v", err)
		}

		_, err = store.CreatePayment(ctx, merchantB, "negative-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setA,
			AmountCents:          -100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrInvalidAmount) {
			t.Fatalf("expected ErrInvalidAmount, got %v", err)
		}
	})

	t.Run("DoubleEntryInvariantAndAuditTrail", func(t *testing.T) {
		sum, err := store.VerifyDoubleEntryInvariant(ctx)
		if err != nil {
			t.Fatalf("VerifyDoubleEntryInvariant failed: %v", err)
		}
		if sum != 0 {
			t.Fatalf("double-entry invariant broken: expected sum 0, got %d", sum)
		}

		events, err := store.ListAuditEvents(ctx, merchantA)
		if err != nil {
			t.Fatalf("ListAuditEvents failed: %v", err)
		}
		if len(events) < 3 {
			t.Fatalf("expected audit trail records for merchant A, got %d", len(events))
		}
	})
}

func TestMemoryStoreContract(t *testing.T) {
	store := NewMemoryStore()
	runLedgerContractSuite(t, store)
}
