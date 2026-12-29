package ledger

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPostgresStoreContract(t *testing.T) {
	adminURL := os.Getenv("AEGISPAY_TEST_DATABASE_URL")
	if adminURL == "" {
		t.Skip("set AEGISPAY_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}

	ctx := context.Background()
	adminStore, err := NewPostgresStore(ctx, adminURL)
	if err != nil {
		t.Fatalf("failed to connect postgres as admin: %v", err)
	}
	defer adminStore.Close()

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "migrations", "001_init.sql"))
	if err != nil {
		t.Fatalf("failed to read migration schema: %v", err)
	}
	if err := adminStore.ApplySchema(ctx, string(schemaBytes)); err != nil {
		t.Fatalf("failed to apply schema: %v", err)
	}

	// Provision least-privilege non-superuser role aegispay_app and run the entire contract suite under it.
	const appRole = "aegispay_app"
	const appPass = "aegispay_test_app_role_pw_2026"
	if err := adminStore.EnsureAppRole(ctx, appRole, appPass); err != nil {
		t.Fatalf("EnsureAppRole failed: %v", err)
	}

	appURL := replaceDBCredentials(t, adminURL, appRole, appPass)
	appStore, err := NewPostgresStore(ctx, appURL)
	if err != nil {
		t.Fatalf("failed to connect postgres as least-privilege role %s: %v", appRole, err)
	}
	defer appStore.Close()

	// Run the full ACID, concurrency, idempotency, anti-BOLA, UTF-8, pagination, and reconciliation suite as aegispay_app.
	runLedgerContractSuite(t, appStore)

	t.Run("AppRoleCannotMutateOrDeleteAuditPaymentsOrLedger", func(t *testing.T) {
		forbidden := []struct {
			name string
			sql  string
		}{
			{"delete_audit_events", `DELETE FROM audit_events`},
			{"update_audit_events", `UPDATE audit_events SET action = 'tampered'`},
			{"truncate_audit_events", `TRUNCATE TABLE audit_events`},
			{"delete_payments", `DELETE FROM payments`},
			{"update_payments", `UPDATE payments SET amount_cents = 1`},
			{"delete_ledger_entries", `DELETE FROM ledger_entries`},
			{"update_ledger_entries", `UPDATE ledger_entries SET amount_cents = 1`},
			{"drop_audit_events", `DROP TABLE audit_events`},
		}

		for _, tc := range forbidden {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := appStore.pool.Exec(ctx, tc.sql); err == nil {
					t.Fatalf("least-privilege violation: %s succeeded for role %s", tc.name, appRole)
				}
			})
		}
	})

	t.Run("CompositeForeignKeyBlocksCrossTenantInsertAtDBLayer", func(t *testing.T) {
		mA := "fk-a-" + uuid.NewString()[:8]
		mB := "fk-b-" + uuid.NewString()[:8]
		opA, _, err := appStore.SeedMerchant(ctx, mA, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed mA failed: %v", err)
		}
		_, setB, err := appStore.SeedMerchant(ctx, mB, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed mB failed: %v", err)
		}

		// Even as admin bypassing Go logic, composite FK (destination_account_id, merchant_id) must reject this row.
		_, err = adminStore.pool.Exec(ctx, `
			INSERT INTO payments (id, merchant_id, idempotency_key, request_hash, source_account_id, destination_account_id, amount_cents, currency, status)
			VALUES ($1, $2, $3, 'hash', $4, $5, 100, 'EUR', 'POSTED')`,
			uuid.New(), mA, "fk-test-"+uuid.NewString(), opA, setB,
		)
		if err == nil {
			t.Fatal("expected composite FK violation when inserting cross-tenant payment directly in PostgreSQL")
		}
	})

	t.Run("DeferredTriggerBlocksUnbalancedLedgerTransaction", func(t *testing.T) {
		mT := "trig-" + uuid.NewString()[:8]
		opT, _, err := appStore.SeedMerchant(ctx, mT, 5_000, "EUR")
		if err != nil {
			t.Fatalf("seed mT failed: %v", err)
		}

		tx, err := adminStore.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatalf("begin tx failed: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		_, err = tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount_cents, signed_amount_cents, currency)
			VALUES ($1, $2, $3, 'CREDIT', 999, 999, 'EUR')`,
			uuid.New(), uuid.New(), opT,
		)
		if err != nil {
			t.Fatalf("insert single leg failed before commit: %v", err)
		}
		if err := tx.Commit(ctx); err == nil {
			t.Fatal("expected deferred constraint trigger to reject unbalanced ledger transaction at COMMIT")
		}
	})
}

func replaceDBCredentials(t *testing.T, rawURL, user, password string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse db url failed: %v", err)
	}
	parsed.User = url.UserPassword(user, password)
	return parsed.String()
}
