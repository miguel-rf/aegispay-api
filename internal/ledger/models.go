package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	ReservedMerchantID = "SYSTEM"

	AccountTypeSystemTreasury = "SYSTEM_TREASURY"
	AccountTypeOperating      = "OPERATING"
	AccountTypeSettlement     = "SETTLEMENT"

	DirectionDebit  = "DEBIT"
	DirectionCredit = "CREDIT"

	PaymentStatusPosted = "POSTED"

	MaxIdempotencyKeyRunes = 128
	MaxReferenceRunes      = 128

	DefaultAuditLimit = 50
	MaxAuditLimit     = 200
)

var (
	ErrNotFound              = errors.New("resource not found")
	ErrReservedMerchant      = errors.New("merchant_id SYSTEM is reserved")
	ErrInsufficientFunds     = errors.New("insufficient funds")
	ErrInvalidAmount         = errors.New("amount_cents must be greater than zero")
	ErrInvalidCurrency       = errors.New("currency must be a 3-letter ISO code")
	ErrInvalidReference      = errors.New("reference must be valid UTF-8, max 128 chars, without control characters")
	ErrCurrencyMismatch      = errors.New("account currency does not match payment currency")
	ErrSameAccount           = errors.New("source and destination accounts must differ")
	ErrIdempotencyConflict   = errors.New("idempotency key reused with different payment parameters")
	ErrMissingIdempotencyKey = errors.New("Idempotency-Key header is required")
	ErrInvalidIdempotencyKey = errors.New("Idempotency-Key must be 1..128 valid UTF-8 chars without control characters")
)

// IsReservedMerchant reports whether merchantID matches the reserved SYSTEM identifier.
func IsReservedMerchant(merchantID string) bool {
	return strings.EqualFold(strings.TrimSpace(merchantID), ReservedMerchantID)
}

// TreasuryAccountID derives the deterministic SYSTEM_TREASURY UUID for a currency.
func TreasuryAccountID(currency string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("aegispay-treasury-"+strings.ToUpper(strings.TrimSpace(currency))))
}

// Account represents a ledger account whose balance is tracked in integer minor units (cents).
type Account struct {
	ID           uuid.UUID `json:"id"`
	MerchantID   string    `json:"merchant_id"`
	AccountType  string    `json:"account_type"`
	Currency     string    `json:"currency"`
	BalanceCents int64     `json:"balance_cents"`
	CreatedAt    time.Time `json:"created_at"`
}

// Payment represents an immutable posted transfer between two accounts owned by the same merchant.
type Payment struct {
	ID                   uuid.UUID `json:"id"`
	MerchantID           string    `json:"merchant_id"`
	IdempotencyKey       string    `json:"idempotency_key"`
	RequestHash          string    `json:"-"`
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountCents          int64     `json:"amount_cents"`
	Currency             string    `json:"currency"`
	Status               string    `json:"status"`
	Reference            string    `json:"reference,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

// LedgerEntry is one leg (DEBIT or CREDIT) of a double-entry financial posting.
type LedgerEntry struct {
	ID                uuid.UUID `json:"id"`
	TransactionID     uuid.UUID `json:"transaction_id"`
	AccountID         uuid.UUID `json:"account_id"`
	Direction         string    `json:"direction"`
	AmountCents       int64     `json:"amount_cents"`
	SignedAmountCents int64     `json:"signed_amount_cents"`
	Currency          string    `json:"currency"`
	CreatedAt         time.Time `json:"created_at"`
}

// FundingTransaction records an explicit administrative treasury funding posting.
type FundingTransaction struct {
	ID                   uuid.UUID
	MerchantID           string
	TreasuryAccountID    uuid.UUID
	DestinationAccountID uuid.UUID
	AmountCents          int64
	Currency             string
	CreatedAt            time.Time
}

// AuditEvent is a transactional traceability record whose metadata preserves exact JSON encoding.
type AuditEvent struct {
	ID             uuid.UUID       `json:"id"`
	MerchantID     string          `json:"merchant_id"`
	Actor          string          `json:"actor"`
	Action         string          `json:"action"`
	ResourceType   string          `json:"resource_type"`
	ResourceID     string          `json:"resource_id"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Metadata       json.RawMessage `json:"metadata,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// CreatePaymentRequest is the merchant input payload for executing an internal transfer.
type CreatePaymentRequest struct {
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountCents          int64     `json:"amount_cents"`
	Currency             string    `json:"currency"`
	Reference            string    `json:"reference,omitempty"`
}

// Validate normalizes and strictly checks domain invariants without silently truncating or accepting control chars.
func (r *CreatePaymentRequest) Validate() error {
	if r.AmountCents <= 0 {
		return ErrInvalidAmount
	}
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	if len(r.Currency) != 3 {
		return ErrInvalidCurrency
	}
	for _, ch := range r.Currency {
		if ch < 'A' || ch > 'Z' {
			return ErrInvalidCurrency
		}
	}
	if r.SourceAccountID == uuid.Nil || r.DestinationAccountID == uuid.Nil {
		return ErrNotFound
	}
	if r.SourceAccountID == r.DestinationAccountID {
		return ErrSameAccount
	}
	r.Reference = strings.TrimSpace(r.Reference)
	if !utf8.ValidString(r.Reference) || utf8.RuneCountInString(r.Reference) > MaxReferenceRunes || hasControlChar(r.Reference) {
		return ErrInvalidReference
	}
	return nil
}

// CanonicalHash produces a deterministic SHA-256 fingerprint for idempotency conflict detection.
func (r CreatePaymentRequest) CanonicalHash() string {
	canonical := fmt.Sprintf(
		"%s|%s|%d|%s|%s",
		r.SourceAccountID.String(),
		r.DestinationAccountID.String(),
		r.AmountCents,
		strings.ToUpper(strings.TrimSpace(r.Currency)),
		strings.TrimSpace(r.Reference),
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// PaymentResult wraps the payment and indicates whether it was replayed from an earlier idempotent request.
type PaymentResult struct {
	Payment  Payment `json:"payment"`
	Replayed bool    `json:"replayed"`
}

// ReconciliationReport summarizes full accounting and audit integrity on a single consistent snapshot.
type ReconciliationReport struct {
	UnbalancedTransactions     int `json:"unbalanced_transactions"`
	OrphanOrMismatchedPayments int `json:"orphan_or_mismatched_payments"`
	OrphanLedgerTransactions   int `json:"orphan_ledger_transactions"`
	CurrencyMismatches         int `json:"currency_mismatches"`
	AccountBalanceMismatches   int `json:"account_balance_mismatches"`
	AuditEventMismatches       int `json:"audit_event_mismatches"`
}

// OK returns true only when every accounting, origin, currency, balance, and audit check passes.
func (r ReconciliationReport) OK() bool {
	return r.UnbalancedTransactions == 0 &&
		r.OrphanOrMismatchedPayments == 0 &&
		r.OrphanLedgerTransactions == 0 &&
		r.CurrencyMismatches == 0 &&
		r.AccountBalanceMismatches == 0 &&
		r.AuditEventMismatches == 0
}

// ValidateIdempotencyKey enforces presence, rune bounds, and absence of control characters.
func ValidateIdempotencyKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", ErrMissingIdempotencyKey
	}
	if !utf8.ValidString(key) || utf8.RuneCountInString(key) > MaxIdempotencyKeyRunes || hasControlChar(key) {
		return "", ErrInvalidIdempotencyKey
	}
	return key, nil
}

// NormalizePagination bounds limit/offset for store-level calls.
func NormalizePagination(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = DefaultAuditLimit
	}
	if limit > MaxAuditLimit {
		limit = MaxAuditLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func cloneRawJSON(in json.RawMessage) json.RawMessage {
	if len(in) == 0 {
		return json.RawMessage(`{}`)
	}
	cp := make([]byte, len(in))
	copy(cp, in)
	return json.RawMessage(cp)
}
