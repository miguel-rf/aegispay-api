package ledger

import (
	"context"

	"github.com/google/uuid"
)

// Store defines the runtime transactional ledger and audit contract shared by PostgresStore and MemoryStore.
type Store interface {
	// ListAccounts returns only the accounts owned by merchantID (enforcing tenant isolation / anti-BOLA).
	ListAccounts(ctx context.Context, merchantID string) ([]Account, error)

	// CreatePayment posts an idempotent double-entry transfer between two accounts both owned by merchantID.
	// Any foreign, SYSTEM_TREASURY, or nonexistent account returns ErrNotFound uniformly.
	CreatePayment(ctx context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error)

	// GetPayment retrieves a payment only if it belongs to merchantID (enforcing OWASP API1 anti-BOLA).
	GetPayment(ctx context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error)

	// ListAuditEvents returns paginated audit records belonging to merchantID ordered newest-first.
	ListAuditEvents(ctx context.Context, merchantID string, limit, offset int) ([]AuditEvent, error)

	// ReconcileLedger verifies double-entry balance, payment legs, entry origins, currencies, account balances, and audit events.
	ReconcileLedger(ctx context.Context) (*ReconciliationReport, error)

	// Ping verifies backing store availability for readiness probes.
	Ping(ctx context.Context) error
}

// Seeder is an administrative capability kept separate from normal runtime request handling.
// In PostgreSQL, SeedMerchant requires the administrative owner role (not the least-privilege runtime role).
type Seeder interface {
	SeedMerchant(ctx context.Context, merchantID string, initialBalanceCents int64, currency string) (operatingID, settlementID uuid.UUID, err error)
}
