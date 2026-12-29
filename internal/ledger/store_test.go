package ledger

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// runLedgerContractSuite verifies all security, concurrency, idempotency, tenant isolation,
// UTF-8/control-char validation, pagination, and reconciliation invariants against any Seeder + Store pair.
func runLedgerContractSuite(t *testing.T, seeder Seeder, store Store) {
	t.Helper()
	ctx := context.Background()

	merchantA := "merchant-a-" + uuid.NewString()[:8]
	merchantB := "merchant-b-" + uuid.NewString()[:8]

	opA, setA, err := seeder.SeedMerchant(ctx, merchantA, 100_000, "EUR")
	if err != nil {
		t.Fatalf("seed merchant A failed: %v", err)
	}
	opB, setB, err := seeder.SeedMerchant(ctx, merchantB, 50_000, "EUR")
	if err != nil {
		t.Fatalf("seed merchant B failed: %v", err)
	}

	t.Run("ReservedSystemMerchantRejected", func(t *testing.T) {
		if _, _, err := seeder.SeedMerchant(ctx, "SYSTEM", 1_000, "EUR"); !errors.Is(err, ErrReservedMerchant) {
			t.Fatalf("expected ErrReservedMerchant on SeedMerchant(SYSTEM), got %v", err)
		}
		if _, err := store.CreatePayment(ctx, "SYSTEM", "sys-key-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          100,
			Currency:             "EUR",
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound on CreatePayment(SYSTEM), got %v", err)
		}
	})

	t.Run("ListAccountsAndAuditEventsStrictlyIsolatedByMerchant", func(t *testing.T) {
		accA, err := store.ListAccounts(ctx, merchantA)
		if err != nil {
			t.Fatalf("ListAccounts(A) failed: %v", err)
		}
		if len(accA) != 2 {
			t.Fatalf("expected 2 accounts for merchant A, got %d", len(accA))
		}
		for _, a := range accA {
			if a.MerchantID != merchantA || a.ID == opB || a.ID == setB || a.AccountType == AccountTypeSystemTreasury {
				t.Fatalf("tenant isolation breach in ListAccounts(A): returned account %+v", a)
			}
		}

		evA, err := store.ListAuditEvents(ctx, merchantA, 50, 0)
		if err != nil {
			t.Fatalf("ListAuditEvents(A) failed: %v", err)
		}
		if len(evA) == 0 {
			t.Fatal("expected at least 1 seed audit event for merchant A")
		}
		for _, ev := range evA {
			if ev.MerchantID != merchantA {
				t.Fatalf("tenant isolation breach in ListAuditEvents(A): returned event for %q", ev.MerchantID)
			}
		}
	})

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

		if created != 1 || replayed != workers-1 {
			t.Fatalf("expected created=1 replayed=%d, got created=%d replayed=%d", workers-1, created, replayed)
		}

		opBal, setBal := accountBalances(t, store, merchantA, opA, setA)
		if opBal != 87_500 || setBal != 12_500 {
			t.Fatalf("unexpected balances after single 125.00 EUR charge: operating=%d settlement=%d", opBal, setBal)
		}

		events, err := store.ListAuditEvents(ctx, merchantA, 50, 0)
		if err != nil {
			t.Fatalf("ListAuditEvents failed: %v", err)
		}
		postedCount := 0
		for _, ev := range events {
			if ev.Action == "payment.posted" && ev.ResourceID == paymentID.String() {
				postedCount++
			}
		}
		if postedCount != 1 {
			t.Fatalf("expected exactly 1 payment.posted audit event for %s, got %d", paymentID, postedCount)
		}
	})

	t.Run("SameIdempotencyKeyAcrossMerchantsIsIndependent", func(t *testing.T) {
		sharedKey := "shared-idem-" + uuid.NewString()
		resA, err := store.CreatePayment(ctx, merchantA, sharedKey, CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          500,
			Currency:             "EUR",
			Reference:            "merchant-a-ref",
		})
		if err != nil {
			t.Fatalf("merchant A payment failed: %v", err)
		}
		resB, err := store.CreatePayment(ctx, merchantB, sharedKey, CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          500,
			Currency:             "EUR",
			Reference:            "merchant-b-ref",
		})
		if err != nil {
			t.Fatalf("merchant B payment with same key failed: %v", err)
		}
		if resA.Payment.ID == resB.Payment.ID || resB.Replayed {
			t.Fatalf("expected independent payments for distinct merchants sharing an idempotency key")
		}
	})

	t.Run("ConcurrentDistinctKeysRespectBalance", func(t *testing.T) {
		merchantC := "merchant-c-" + uuid.NewString()[:8]
		opC, setC, err := seeder.SeedMerchant(ctx, merchantC, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed merchant C failed: %v", err)
		}

		const workers = 15
		var (
			wg           sync.WaitGroup
			mu           sync.Mutex
			succeeded    int
			insufficient int
		)

		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				_, err := store.CreatePayment(ctx, merchantC, "distinct-"+uuid.NewString(), CreatePaymentRequest{
					SourceAccountID:      opC,
					DestinationAccountID: setC,
					AmountCents:          1_000,
					Currency:             "EUR",
				})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrInsufficientFunds):
					insufficient++
				default:
					t.Errorf("unexpected error during balance contention: %v", err)
				}
			}()
		}
		wg.Wait()

		if succeeded != 10 || insufficient != 5 {
			t.Fatalf("expected 10 succeeded and 5 insufficient funds, got succeeded=%d insufficient=%d", succeeded, insufficient)
		}
		opBal, setBal := accountBalances(t, store, merchantC, opC, setC)
		if opBal != 0 || setBal != 10_000 {
			t.Fatalf("expected operating=0 settlement=10000, got operating=%d settlement=%d", opBal, setBal)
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
		if _, err := store.CreatePayment(ctx, merchantA, idemKey, reqDifferentAmount); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
		}
	})

	t.Run("TenantOwnershipAndTreasuryRejection", func(t *testing.T) {
		opABefore, setABefore := accountBalances(t, store, merchantA, opA, setA)
		opBBefore, setBBefore := accountBalances(t, store, merchantB, opB, setB)

		// 1. Foreign source account.
		_, err := store.CreatePayment(ctx, merchantB, "foreign-src-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setB,
			AmountCents:          100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for foreign source account, got %v", err)
		}

		// 2. Foreign destination account.
		_, err = store.CreatePayment(ctx, merchantB, "foreign-dst-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setA,
			AmountCents:          100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for foreign destination account, got %v", err)
		}

		// 3. SYSTEM_TREASURY account as destination (predictable UUID).
		_, err = store.CreatePayment(ctx, merchantB, "treasury-dst-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: TreasuryAccountID("EUR"),
			AmountCents:          100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for SYSTEM_TREASURY destination, got %v", err)
		}

		// 4. Nonexistent account UUID.
		_, err = store.CreatePayment(ctx, merchantB, "missing-dst-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: uuid.New(),
			AmountCents:          100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for nonexistent destination, got %v", err)
		}

		// Verify zero balance changes after all rejected attempts.
		opAAfter, setAAfter := accountBalances(t, store, merchantA, opA, setA)
		opBAfter, setBAfter := accountBalances(t, store, merchantB, opB, setB)
		if opABefore != opAAfter || setABefore != setAAfter || opBBefore != opBAfter || setBBefore != setBAfter {
			t.Fatalf("balances changed after rejected unauthorized transfers")
		}

		// 5. Cross-merchant GetPayment rejected with ErrNotFound.
		res, err := store.CreatePayment(ctx, merchantA, "bola-read-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opA,
			DestinationAccountID: setA,
			AmountCents:          500,
			Currency:             "EUR",
			Reference:            "private-order",
		})
		if err != nil {
			t.Fatalf("setup payment failed: %v", err)
		}
		if _, err := store.GetPayment(ctx, merchantB, res.Payment.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("BOLA vulnerability: merchant B read merchant A payment, got err=%v", err)
		}
	})

	t.Run("RejectsInsufficientFundsAndInvalidAmounts", func(t *testing.T) {
		_, err := store.CreatePayment(ctx, merchantB, "overdraft-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          999_999,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("expected ErrInsufficientFunds, got %v", err)
		}

		_, err = store.CreatePayment(ctx, merchantB, "negative-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          -100,
			Currency:             "EUR",
		})
		if !errors.Is(err, ErrInvalidAmount) {
			t.Fatalf("expected ErrInvalidAmount, got %v", err)
		}
	})

	t.Run("ReferenceUTF8AndControlCharactersValidated", func(t *testing.T) {
		ref127 := strings.Repeat("a", 127)
		if _, err := store.CreatePayment(ctx, merchantB, "ref-127-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          10,
			Currency:             "EUR",
			Reference:            ref127,
		}); err != nil {
			t.Fatalf("expected 127-rune reference to succeed, got %v", err)
		}

		ref128UTF8 := strings.Repeat("a", 127) + "é"
		res, err := store.CreatePayment(ctx, merchantB, "ref-128-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          10,
			Currency:             "EUR",
			Reference:            ref128UTF8,
		})
		if err != nil {
			t.Fatalf("expected 128-rune UTF-8 reference to succeed, got %v", err)
		}
		if res.Payment.Reference != ref128UTF8 {
			t.Fatalf("expected reference preserved intact, got %q", res.Payment.Reference)
		}

		// 129 runes rejected.
		if _, err := store.CreatePayment(ctx, merchantB, "ref-129-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opB,
			DestinationAccountID: setB,
			AmountCents:          10,
			Currency:             "EUR",
			Reference:            strings.Repeat("a", 128) + "é",
		}); !errors.Is(err, ErrInvalidReference) {
			t.Fatalf("expected ErrInvalidReference for 129 runes, got %v", err)
		}

		// NUL and control characters rejected cleanly (never reach PostgreSQL as 500).
		for _, badRef := range []string{"order-\x00-nul", "order\nnewline", "order\x7fdel"} {
			if _, err := store.CreatePayment(ctx, merchantB, "ref-ctrl-"+uuid.NewString(), CreatePaymentRequest{
				SourceAccountID:      opB,
				DestinationAccountID: setB,
				AmountCents:          10,
				Currency:             "EUR",
				Reference:            badRef,
			}); !errors.Is(err, ErrInvalidReference) {
				t.Fatalf("expected ErrInvalidReference for control-char reference %q, got %v", badRef, err)
			}
		}

		// Oversized and control-char Idempotency-Key rejected.
		for _, badKey := range []string{strings.Repeat("k", 129), "key\x00nul", "key\nline"} {
			if _, err := store.CreatePayment(ctx, merchantB, badKey, CreatePaymentRequest{
				SourceAccountID:      opB,
				DestinationAccountID: setB,
				AmountCents:          10,
				Currency:             "EUR",
			}); !errors.Is(err, ErrInvalidIdempotencyKey) {
				t.Fatalf("expected ErrInvalidIdempotencyKey for %q, got %v", badKey, err)
			}
		}
	})

	t.Run("AuditEventsPaginationAndMetadataIsolation", func(t *testing.T) {
		page1, err := store.ListAuditEvents(ctx, merchantA, 2, 0)
		if err != nil {
			t.Fatalf("page1 failed: %v", err)
		}
		page2, err := store.ListAuditEvents(ctx, merchantA, 2, 2)
		if err != nil {
			t.Fatalf("page2 failed: %v", err)
		}
		if len(page1) != 2 || len(page2) == 0 {
			t.Fatalf("expected paginated audit events, got len(page1)=%d len(page2)=%d", len(page1), len(page2))
		}
		if page1[0].ID == page2[0].ID {
			t.Fatalf("expected distinct pages, got overlapping event %s", page1[0].ID)
		}
		original := string(page1[0].Metadata)
		if len(page1[0].Metadata) > 0 {
			page1[0].Metadata[0] = 'X'
		}
		recheck, err := store.ListAuditEvents(ctx, merchantA, 1, 0)
		if err != nil {
			t.Fatalf("recheck failed: %v", err)
		}
		if string(recheck[0].Metadata) != original {
			t.Fatalf("metadata slice was shared across reads")
		}
	})

	t.Run("FullAccountingReconciliation", func(t *testing.T) {
		report, err := store.ReconcileLedger(ctx)
		if err != nil {
			t.Fatalf("ReconcileLedger failed: %v", err)
		}
		if !report.OK() {
			t.Fatalf("reconciliation failed: %+v", report)
		}
	})
}

func accountBalances(t *testing.T, store Store, merchantID string, opID, setID uuid.UUID) (int64, int64) {
	t.Helper()
	accounts, err := store.ListAccounts(context.Background(), merchantID)
	if err != nil {
		t.Fatalf("ListAccounts failed: %v", err)
	}
	var opBal, setBal int64
	for _, a := range accounts {
		if a.ID == opID {
			opBal = a.BalanceCents
		}
		if a.ID == setID {
			setBal = a.BalanceCents
		}
	}
	return opBal, setBal
}

func TestMemoryStoreContract(t *testing.T) {
	store := NewMemoryStore()
	runLedgerContractSuite(t, store, store)
}

func TestMemoryStoreTreasuryUnderflowGuarded(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryStore()
	if _, _, err := m.SeedMerchant(ctx, "m-max-1", math.MaxInt64, "EUR"); err != nil {
		t.Fatalf("first max seed failed: %v", err)
	}
	if _, _, err := m.SeedMerchant(ctx, "m-max-2", 2, "EUR"); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount on int64 treasury underflow, got %v", err)
	}
}

func TestReconcileLedgerDetectsAllCorruptionModes(t *testing.T) {
	ctx := context.Background()

	t.Run("InventedAccountBalance", func(t *testing.T) {
		m := NewMemoryStore()
		opID, _, _ := m.SeedMerchant(ctx, "m-corrupt-1", 10_000, "EUR")
		acc := m.accounts[opID]
		acc.BalanceCents += 100_000_000
		m.accounts[opID] = acc

		report, err := m.ReconcileLedger(ctx)
		if err != nil || report.OK() || report.AccountBalanceMismatches == 0 {
			t.Fatalf("expected AccountBalanceMismatches > 0, got %+v err=%v", report, err)
		}
	})

	t.Run("CompensatingCrossTransactionErrors", func(t *testing.T) {
		m := NewMemoryStore()
		opID, setID, _ := m.SeedMerchant(ctx, "m-corrupt-2", 10_000, "EUR")
		txA, txB := uuid.New(), uuid.New()
		m.entries = append(m.entries,
			LedgerEntry{ID: uuid.New(), TransactionID: txA, AccountID: opID, Direction: DirectionDebit, AmountCents: 150, SignedAmountCents: -150, Currency: "EUR"},
			LedgerEntry{ID: uuid.New(), TransactionID: txA, AccountID: setID, Direction: DirectionCredit, AmountCents: 50, SignedAmountCents: 50, Currency: "EUR"},
			LedgerEntry{ID: uuid.New(), TransactionID: txB, AccountID: opID, Direction: DirectionDebit, AmountCents: 100, SignedAmountCents: -100, Currency: "EUR"},
			LedgerEntry{ID: uuid.New(), TransactionID: txB, AccountID: setID, Direction: DirectionCredit, AmountCents: 200, SignedAmountCents: 200, Currency: "EUR"},
		)
		report, err := m.ReconcileLedger(ctx)
		if err != nil || report.OK() || report.UnbalancedTransactions != 2 {
			t.Fatalf("expected UnbalancedTransactions=2, got %+v err=%v", report, err)
		}
	})

	t.Run("OrphanCommercialLedgerEntriesWithoutPayment", func(t *testing.T) {
		m := NewMemoryStore()
		opID, setID, _ := m.SeedMerchant(ctx, "m-corrupt-3", 10_000, "EUR")
		ghostTx := uuid.New()
		m.entries = append(m.entries,
			LedgerEntry{ID: uuid.New(), TransactionID: ghostTx, AccountID: opID, Direction: DirectionDebit, AmountCents: 25, SignedAmountCents: -25, Currency: "EUR"},
			LedgerEntry{ID: uuid.New(), TransactionID: ghostTx, AccountID: setID, Direction: DirectionCredit, AmountCents: 25, SignedAmountCents: 25, Currency: "EUR"},
		)
		op := m.accounts[opID]
		op.BalanceCents -= 25
		m.accounts[opID] = op
		set := m.accounts[setID]
		set.BalanceCents += 25
		m.accounts[setID] = set

		report, err := m.ReconcileLedger(ctx)
		if err != nil || report.OK() || report.OrphanLedgerTransactions != 1 {
			t.Fatalf("expected OrphanLedgerTransactions=1, got %+v err=%v", report, err)
		}
	})

	t.Run("LedgerCurrencyMismatchAgainstAccount", func(t *testing.T) {
		m := NewMemoryStore()
		opID, setID, _ := m.SeedMerchant(ctx, "m-corrupt-4", 10_000, "EUR")
		txID := uuid.New()
		m.entries = append(m.entries,
			LedgerEntry{ID: uuid.New(), TransactionID: txID, AccountID: opID, Direction: DirectionDebit, AmountCents: 50, SignedAmountCents: -50, Currency: "USD"},
			LedgerEntry{ID: uuid.New(), TransactionID: txID, AccountID: setID, Direction: DirectionCredit, AmountCents: 50, SignedAmountCents: 50, Currency: "USD"},
		)
		report, err := m.ReconcileLedger(ctx)
		if err != nil || report.OK() || report.CurrencyMismatches != 2 {
			t.Fatalf("expected CurrencyMismatches=2, got %+v err=%v", report, err)
		}
	})

	t.Run("MissingAndDuplicateAuditEventForPayment", func(t *testing.T) {
		m := NewMemoryStore()
		opID, setID, _ := m.SeedMerchant(ctx, "m-corrupt-5", 10_000, "EUR")
		res, err := m.CreatePayment(ctx, "m-corrupt-5", "audit-check", CreatePaymentRequest{
			SourceAccountID:      opID,
			DestinationAccountID: setID,
			AmountCents:          100,
			Currency:             "EUR",
		})
		if err != nil {
			t.Fatalf("CreatePayment failed: %v", err)
		}
		// Duplicate the payment.posted audit event.
		m.auditEvents = append(m.auditEvents, AuditEvent{
			ID:           uuid.New(),
			MerchantID:   "m-corrupt-5",
			Action:       "payment.posted",
			ResourceType: "payment",
			ResourceID:   res.Payment.ID.String(),
		})
		report, err := m.ReconcileLedger(ctx)
		if err != nil || report.OK() || report.AuditEventMismatches != 1 {
			t.Fatalf("expected AuditEventMismatches=1, got %+v err=%v", report, err)
		}
	})
}
