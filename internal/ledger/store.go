package ledger

import (
	"context"

	"github.com/google/uuid"
)

// Store defines the transactional ledger and audit contract shared by the PostgreSQL and in-memory implementations.
type Store interface {
	// SeedMerchant ensures a merchant has an OPERATING and SETTLEMENT account funded via double-entry from SYSTEM_TREASURY.
	SeedMerchant(ctx context.Context, merchantID string, initialBalanceCents int64, currency string) (operatingID, settlementID uuid.UUID, err error)

	// ListAccounts returns only the accounts owned by merchantID (enforcing tenant isolation / anti-BOLA).
	ListAccounts(ctx context.Context, merchantID string) ([]Account, error)

	// CreatePayment posts a double-entry payment atomically with per-merchant idempotency and source-account ownership validation.
	CreatePayment(ctx context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error)

	// GetPayment retrieves a payment only if it belongs to merchantID (enforcing OWASP API1 anti-BOLA).
	GetPayment(ctx context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error)

	// ListAuditEvents returns append-only audit records belonging to merchantID.
	ListAuditEvents(ctx context.Context, merchantID string) ([]AuditEvent, error)

	// VerifyDoubleEntryInvariant returns SUM(signed_amount_cents) across all ledger_entries (must always equal 0).
	VerifyDoubleEntryInvariant(ctx context.Context) (int64, error)

	// Ping verifies backing store availability for readiness probes.
	Ping(ctx context.Context) error
}
