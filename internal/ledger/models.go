package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	AccountTypeSystemTreasury = "SYSTEM_TREASURY"
	AccountTypeOperating      = "OPERATING"
	AccountTypeSettlement     = "SETTLEMENT"

	DirectionDebit  = "DEBIT"
	DirectionCredit = "CREDIT"

	PaymentStatusPosted = "POSTED"
)

var (
	ErrNotFound              = errors.New("resource not found")
	ErrInsufficientFunds     = errors.New("insufficient funds")
	ErrInvalidAmount         = errors.New("amount_cents must be greater than zero")
	ErrInvalidCurrency       = errors.New("currency must be a 3-letter ISO code")
	ErrCurrencyMismatch      = errors.New("account currency does not match payment currency")
	ErrSameAccount           = errors.New("source and destination accounts must differ")
	ErrIdempotencyConflict   = errors.New("idempotency key reused with different payment parameters")
	ErrMissingIdempotencyKey = errors.New("Idempotency-Key header is required")
)

// Account represents a ledger account whose balance is tracked in integer minor units (cents).
type Account struct {
	ID           uuid.UUID `json:"id"`
	MerchantID   string    `json:"merchant_id"`
	AccountType  string    `json:"account_type"`
	Currency     string    `json:"currency"`
	BalanceCents int64     `json:"balance_cents"`
	CreatedAt    time.Time `json:"created_at"`
}

// Payment represents an immutable posted transfer between two accounts.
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

// AuditEvent is an append-only traceability record for security and regulatory auditing.
type AuditEvent struct {
	ID             uuid.UUID      `json:"id"`
	MerchantID     string         `json:"merchant_id"`
	Actor          string         `json:"actor"`
	Action         string         `json:"action"`
	ResourceType   string         `json:"resource_type"`
	ResourceID     string         `json:"resource_id"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
}

// CreatePaymentRequest is the merchant input payload for executing a transfer.
type CreatePaymentRequest struct {
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountCents          int64     `json:"amount_cents"`
	Currency             string    `json:"currency"`
	Reference            string    `json:"reference,omitempty"`
}

// Validate normalizes and checks domain invariants on a payment request.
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
	if len(r.Reference) > 128 {
		r.Reference = r.Reference[:128]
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
