package ledger

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// MemoryStore is a thread-safe, in-memory reference implementation of Store
// with identical ACID, idempotency, double-entry, and anti-BOLA semantics to PostgresStore.
type MemoryStore struct {
	mu           sync.Mutex
	accounts     map[uuid.UUID]Account
	payments     map[uuid.UUID]Payment
	idempotency  map[string]uuid.UUID // key: merchantID + "\x00" + idempotencyKey
	entries      []LedgerEntry
	auditEvents  []AuditEvent
}

// NewMemoryStore creates an empty initialized in-memory ledger store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		accounts:    make(map[uuid.UUID]Account),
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
	treasuryID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("aegispay-treasury-"+currency))
	if _, ok := m.accounts[treasuryID]; !ok {
		m.accounts[treasuryID] = Account{
			ID:           treasuryID,
			MerchantID:   "SYSTEM",
			AccountType:  AccountTypeSystemTreasury,
			Currency:     currency,
			BalanceCents: 0,
			CreatedAt:    now,
		}
	}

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
		treasury := m.accounts[treasuryID]
		treasury.BalanceCents -= initialBalanceCents
		m.accounts[treasuryID] = treasury

		op := m.accounts[opID]
		op.BalanceCents += initialBalanceCents
		m.accounts[opID] = op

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

	m.auditEvents = append(m.auditEvents, AuditEvent{
		ID:           uuid.New(),
		MerchantID:   merchantID,
		Actor:        "system:seed",
		Action:       "merchant.seeded",
		ResourceType: "account",
		ResourceID:   opID.String(),
		Metadata: map[string]any{
			"initial_balance_cents": initialBalanceCents,
			"currency":              currency,
		},
		CreatedAt: now,
	})

	return opID, setID, nil
}

func (m *MemoryStore) ListAccounts(_ context.Context, merchantID string) ([]Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]Account, 0)
	for _, acc := range m.accounts {
		if acc.MerchantID == merchantID {
			out = append(out, acc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID.String() < out[j].ID.String()
	})
	return out, nil
}

func (m *MemoryStore) CreatePayment(_ context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return nil, ErrMissingIdempotencyKey
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	reqHash := req.CanonicalHash()
	idemComposite := merchantID + "\x00" + idempotencyKey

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
	if !okSrc || !okDst {
		return nil, ErrNotFound
	}
	// Anti-BOLA (OWASP API1:2023): merchant can only debit accounts it owns.
	if src.MerchantID != merchantID {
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
		IdempotencyKey:       idempotencyKey,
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

	m.auditEvents = append(m.auditEvents, AuditEvent{
		ID:             uuid.New(),
		MerchantID:     merchantID,
		Actor:          "merchant:" + merchantID,
		Action:         "payment.posted",
		ResourceType:   "payment",
		ResourceID:     paymentID.String(),
		IdempotencyKey: idempotencyKey,
		Metadata: map[string]any{
			"source_account_id":      src.ID.String(),
			"destination_account_id": dst.ID.String(),
			"amount_cents":           req.AmountCents,
			"currency":               req.Currency,
		},
		CreatedAt: now,
	})

	return &PaymentResult{
		Payment:  payment,
		Replayed: false,
	}, nil
}

func (m *MemoryStore) GetPayment(_ context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.payments[paymentID]
	if !ok || p.MerchantID != merchantID {
		return nil, ErrNotFound
	}
	return &p, nil
}

func (m *MemoryStore) ListAuditEvents(_ context.Context, merchantID string) ([]AuditEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]AuditEvent, 0)
	for _, ev := range m.auditEvents {
		if ev.MerchantID == merchantID {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (m *MemoryStore) VerifyDoubleEntryInvariant(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var sum int64
	for _, e := range m.entries {
		sum += e.SignedAmountCents
	}
	return sum, nil
}
