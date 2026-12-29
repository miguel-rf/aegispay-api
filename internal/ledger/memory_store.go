package ledger

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// MemoryStore is a thread-safe, in-memory reference implementation of Store and Seeder
// enforcing identical ACID, idempotency, tenant-ownership, and reconciliation semantics to PostgresStore.
type MemoryStore struct {
	mu          sync.Mutex
	accounts    map[uuid.UUID]Account
	fundings    map[uuid.UUID]FundingTransaction
	payments    map[uuid.UUID]Payment
	idempotency map[string]uuid.UUID // key: merchantID + "\x00" + idempotencyKey
	entries     []LedgerEntry
	auditEvents []AuditEvent
}

// NewMemoryStore creates an empty initialized in-memory ledger store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		accounts:    make(map[uuid.UUID]Account),
		fundings:    make(map[uuid.UUID]FundingTransaction),
		payments:    make(map[uuid.UUID]Payment),
		idempotency: make(map[string]uuid.UUID),
	}
}

func (m *MemoryStore) Ping(_ context.Context) error {
	return nil
}

func (m *MemoryStore) SeedMerchant(_ context.Context, merchantID string, initialBalanceCents int64, currency string) (uuid.UUID, uuid.UUID, error) {
	merchantID = strings.TrimSpace(merchantID)
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if merchantID == "" {
		return uuid.Nil, uuid.Nil, ErrNotFound
	}
	if IsReservedMerchant(merchantID) {
		return uuid.Nil, uuid.Nil, ErrReservedMerchant
	}
	if len(currency) != 3 {
		return uuid.Nil, uuid.Nil, ErrInvalidCurrency
	}
	if initialBalanceCents < 0 {
		return uuid.Nil, uuid.Nil, ErrInvalidAmount
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var existingOp, existingSet uuid.UUID
	for _, acc := range m.accounts {
		if acc.MerchantID == merchantID && acc.Currency == currency {
			if acc.AccountType == AccountTypeOperating {
				existingOp = acc.ID
			}
			if acc.AccountType == AccountTypeSettlement {
				existingSet = acc.ID
			}
		}
	}
	if existingOp != uuid.Nil && existingSet != uuid.Nil {
		return existingOp, existingSet, nil
	}

	now := time.Now().UTC()
	treasuryID := TreasuryAccountID(currency)
	treasury, ok := m.accounts[treasuryID]
	if !ok {
		treasury = Account{
			ID:           treasuryID,
			MerchantID:   ReservedMerchantID,
			AccountType:  AccountTypeSystemTreasury,
			Currency:     currency,
			BalanceCents: 0,
			CreatedAt:    now,
		}
	}

	if initialBalanceCents > 0 && treasury.BalanceCents < math.MinInt64+initialBalanceCents {
		return uuid.Nil, uuid.Nil, ErrInvalidAmount
	}

	m.accounts[treasuryID] = treasury

	opID := uuid.New()
	setID := uuid.New()
	m.accounts[opID] = Account{
		ID:           opID,
		MerchantID:   merchantID,
		AccountType:  AccountTypeOperating,
		Currency:     currency,
		BalanceCents: 0,
		CreatedAt:    now,
	}
	m.accounts[setID] = Account{
		ID:           setID,
		MerchantID:   merchantID,
		AccountType:  AccountTypeSettlement,
		Currency:     currency,
		BalanceCents: 0,
		CreatedAt:    now,
	}

	if initialBalanceCents > 0 {
		txID := uuid.New()
		treasury.BalanceCents -= initialBalanceCents
		m.accounts[treasuryID] = treasury

		op := m.accounts[opID]
		op.BalanceCents += initialBalanceCents
		m.accounts[opID] = op

		m.fundings[txID] = FundingTransaction{
			ID:                   txID,
			MerchantID:           merchantID,
			TreasuryAccountID:    treasuryID,
			DestinationAccountID: opID,
			AmountCents:          initialBalanceCents,
			Currency:             currency,
			CreatedAt:            now,
		}

		m.entries = append(m.entries,
			LedgerEntry{
				ID:                uuid.New(),
				TransactionID:     txID,
				AccountID:         treasuryID,
				Direction:         DirectionDebit,
				AmountCents:       initialBalanceCents,
				SignedAmountCents: -initialBalanceCents,
				Currency:          currency,
				CreatedAt:         now,
			},
			LedgerEntry{
				ID:                uuid.New(),
				TransactionID:     txID,
				AccountID:         opID,
				Direction:         DirectionCredit,
				AmountCents:       initialBalanceCents,
				SignedAmountCents: initialBalanceCents,
				Currency:          currency,
				CreatedAt:         now,
			},
		)
	}

	metaBytes, err := json.Marshal(map[string]any{
		"initial_balance_cents": initialBalanceCents,
		"currency":              currency,
	})
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}

	m.auditEvents = append(m.auditEvents, AuditEvent{
		ID:           uuid.New(),
		MerchantID:   merchantID,
		Actor:        "system:seed",
		Action:       "merchant.seeded",
		ResourceType: "account",
		ResourceID:   opID.String(),
		Metadata:     json.RawMessage(metaBytes),
		CreatedAt:    now,
	})

	return opID, setID, nil
}

func (m *MemoryStore) ListAccounts(_ context.Context, merchantID string) ([]Account, error) {
	if IsReservedMerchant(merchantID) {
		return []Account{}, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]Account, 0)
	for _, acc := range m.accounts {
		if acc.MerchantID == merchantID && acc.AccountType != AccountTypeSystemTreasury {
			out = append(out, acc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID.String() < out[j].ID.String()
	})
	return out, nil
}

func (m *MemoryStore) CreatePayment(_ context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error) {
	if IsReservedMerchant(merchantID) {
		return nil, ErrNotFound
	}
	cleanKey, err := ValidateIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	reqHash := req.CanonicalHash()
	idemComposite := merchantID + "\x00" + cleanKey

	m.mu.Lock()
	defer m.mu.Unlock()

	if existingID, ok := m.idempotency[idemComposite]; ok {
		existing := m.payments[existingID]
		if existing.RequestHash != reqHash {
			return nil, ErrIdempotencyConflict
		}
		return &PaymentResult{
			Payment:  existing,
			Replayed: true,
		}, nil
	}

	src, okSrc := m.accounts[req.SourceAccountID]
	dst, okDst := m.accounts[req.DestinationAccountID]
	if !okSrc || !okDst ||
		src.MerchantID != merchantID || dst.MerchantID != merchantID ||
		src.AccountType == AccountTypeSystemTreasury || dst.AccountType == AccountTypeSystemTreasury {
		return nil, ErrNotFound
	}
	if src.Currency != req.Currency || dst.Currency != req.Currency {
		return nil, ErrCurrencyMismatch
	}
	if src.BalanceCents < req.AmountCents {
		return nil, ErrInsufficientFunds
	}
	if dst.BalanceCents > math.MaxInt64-req.AmountCents {
		return nil, ErrInvalidAmount
	}

	now := time.Now().UTC()
	paymentID := uuid.New()

	src.BalanceCents -= req.AmountCents
	dst.BalanceCents += req.AmountCents
	m.accounts[src.ID] = src
	m.accounts[dst.ID] = dst

	payment := Payment{
		ID:                   paymentID,
		MerchantID:           merchantID,
		IdempotencyKey:       cleanKey,
		RequestHash:          reqHash,
		SourceAccountID:      src.ID,
		DestinationAccountID: dst.ID,
		AmountCents:          req.AmountCents,
		Currency:             req.Currency,
		Status:               PaymentStatusPosted,
		Reference:            req.Reference,
		CreatedAt:            now,
	}
	m.payments[paymentID] = payment
	m.idempotency[idemComposite] = paymentID

	m.entries = append(m.entries,
		LedgerEntry{
			ID:                uuid.New(),
			TransactionID:     paymentID,
			AccountID:         src.ID,
			Direction:         DirectionDebit,
			AmountCents:       req.AmountCents,
			SignedAmountCents: -req.AmountCents,
			Currency:          req.Currency,
			CreatedAt:         now,
		},
		LedgerEntry{
			ID:                uuid.New(),
			TransactionID:     paymentID,
			AccountID:         dst.ID,
			Direction:         DirectionCredit,
			AmountCents:       req.AmountCents,
			SignedAmountCents: req.AmountCents,
			Currency:          req.Currency,
			CreatedAt:         now,
		},
	)

	metaBytes, err := json.Marshal(map[string]any{
		"source_account_id":      src.ID.String(),
		"destination_account_id": dst.ID.String(),
		"amount_cents":           req.AmountCents,
		"currency":               req.Currency,
	})
	if err != nil {
		return nil, err
	}

	m.auditEvents = append(m.auditEvents, AuditEvent{
		ID:             uuid.New(),
		MerchantID:     merchantID,
		Actor:          "merchant:" + merchantID,
		Action:         "payment.posted",
		ResourceType:   "payment",
		ResourceID:     paymentID.String(),
		IdempotencyKey: cleanKey,
		Metadata:       json.RawMessage(metaBytes),
		CreatedAt:      now,
	})

	return &PaymentResult{
		Payment:  payment,
		Replayed: false,
	}, nil
}

func (m *MemoryStore) GetPayment(_ context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error) {
	if IsReservedMerchant(merchantID) {
		return nil, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.payments[paymentID]
	if !ok || p.MerchantID != merchantID {
		return nil, ErrNotFound
	}
	return &p, nil
}

func (m *MemoryStore) ListAuditEvents(_ context.Context, merchantID string, limit, offset int) ([]AuditEvent, error) {
	limit, offset = NormalizePagination(limit, offset)

	m.mu.Lock()
	defer m.mu.Unlock()

	matched := make([]AuditEvent, 0)
	for _, ev := range m.auditEvents {
		if ev.MerchantID == merchantID {
			evCopy := ev
			evCopy.Metadata = cloneRawJSON(ev.Metadata)
			matched = append(matched, evCopy)
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID.String() > matched[j].ID.String()
	})

	if offset >= len(matched) {
		return []AuditEvent{}, nil
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[offset:end], nil
}

func (m *MemoryStore) ReconcileLedger(_ context.Context) (*ReconciliationReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	report := &ReconciliationReport{}

	type txKey struct {
		txID     uuid.UUID
		currency string
	}
	type txAgg struct {
		count   int
		debits  int
		credits int
		sum     int64
	}

	txGroups := make(map[txKey]*txAgg)
	entriesByTx := make(map[uuid.UUID][]LedgerEntry)
	computedBalances := make(map[uuid.UUID]int64)
	seenTxIDs := make(map[uuid.UUID]struct{})

	for _, e := range m.entries {
		k := txKey{txID: e.TransactionID, currency: e.Currency}
		agg, ok := txGroups[k]
		if !ok {
			agg = &txAgg{}
			txGroups[k] = agg
		}
		agg.count++
		if e.Direction == DirectionDebit {
			agg.debits++
		}
		if e.Direction == DirectionCredit {
			agg.credits++
		}
		agg.sum += e.SignedAmountCents

		entriesByTx[e.TransactionID] = append(entriesByTx[e.TransactionID], e)
		computedBalances[e.AccountID] += e.SignedAmountCents
		seenTxIDs[e.TransactionID] = struct{}{}

		if acc, ok := m.accounts[e.AccountID]; !ok || acc.Currency != e.Currency {
			report.CurrencyMismatches++
		}
	}

	for _, agg := range txGroups {
		if agg.count != 2 || agg.debits != 1 || agg.credits != 1 || agg.sum != 0 {
			report.UnbalancedTransactions++
		}
	}

	for txID := range seenTxIDs {
		_, isPayment := m.payments[txID]
		_, isFunding := m.fundings[txID]
		if !isPayment && !isFunding {
			report.OrphanLedgerTransactions++
		}
	}

	type auditKey struct {
		merchantID string
		resourceID string
	}
	auditCounts := make(map[auditKey]int)
	for _, ev := range m.auditEvents {
		if ev.Action == "payment.posted" {
			auditCounts[auditKey{merchantID: ev.MerchantID, resourceID: ev.ResourceID}]++
		}
	}

	for _, p := range m.payments {
		legs := entriesByTx[p.ID]
		if len(legs) != 2 {
			report.OrphanOrMismatchedPayments++
		} else {
			var hasDebit, hasCredit bool
			for _, leg := range legs {
				if leg.Direction == DirectionDebit && leg.AccountID == p.SourceAccountID &&
					leg.AmountCents == p.AmountCents && leg.Currency == p.Currency {
					hasDebit = true
				}
				if leg.Direction == DirectionCredit && leg.AccountID == p.DestinationAccountID &&
					leg.AmountCents == p.AmountCents && leg.Currency == p.Currency {
					hasCredit = true
				}
			}
			if !hasDebit || !hasCredit {
				report.OrphanOrMismatchedPayments++
			}
		}

		if auditCounts[auditKey{merchantID: p.MerchantID, resourceID: p.ID.String()}] != 1 {
			report.AuditEventMismatches++
		}
	}

	for id, acc := range m.accounts {
		if acc.BalanceCents != computedBalances[id] {
			report.AccountBalanceMismatches++
		}
	}

	return report, nil
}
