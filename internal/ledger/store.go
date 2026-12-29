package ledger

import (
	"context"

	"github.com/google/uuid"
)

// Store defines the transactional ledger and audit contract shared by PostgresStore and MemoryStore.
type Store interface {
	// SeedMerchant ensures a non-SYSTEM merchant has OPERATING and SETTLEMENT accounts funded via double-entry from SYSTEM_TREASURY.
	SeedMerchant(ctx context.Context, merchantID string, initialBalanceCents int64, currency string) (operatingID, settlementID uuid.UUID, err error)

	// ListAccounts returns only the accounts owned by merchantID (enforcing tenant isolation / anti-BOLA).
	ListAccounts(ctx context.Context, merchantID string) ([]Account, error)

	// CreatePayment posts an idempotent double-entry transfer between two accounts both owned by merchantID.
	// Any foreign, SYSTEM_TREASURY, or nonexistent account returns ErrNotFound uniformly.
	CreatePayment(ctx context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error)

	// GetPayment retrieves a payment only if it belongs to merchantID (enforcing OWASP API1 anti-BOLA).
	GetPayment(ctx context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error)

	// ListAuditEvents returns paginated audit records belonging to merchantID ordered newest-first.
	ListAuditEvents(ctx context.Context, merchantID string, limit, offset int) ([]AuditEvent, error)

	// ReconcileLedger verifies per-(transaction_id, currency) balance, payment-to-entry matching, and account balances.
	ReconcileLedger(ctx context.Context) (*ReconciliationReport, error)

	// Ping verifies backing store availability for readiness probes.
	Ping(ctx context.Context) error
}
