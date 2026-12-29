package ledger

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/miguel-rf/aegispay-api/migrations"
)

func requireIsolatedTestDBURL(t *testing.T) string {
	t.Helper()
	adminURL := os.Getenv("AEGISPAY_TEST_DATABASE_URL")
	if adminURL == "" {
		t.Skip("set AEGISPAY_TEST_DATABASE_URL pointing to a *_test database to run PostgreSQL integration tests")
	}
	parsed, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("invalid AEGISPAY_TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(parsed.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to run destructive/admin integration tests against non-test database %q (database name must end with '_test')", dbName)
	}
	return adminURL
}

func assertPgSQLSTATE(t *testing.T, err error, expectedCode, expectedConstraint string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL error with SQLSTATE %s, got nil", expectedCode)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (SQLSTATE %s), got %T: %v", expectedCode, err, err)
	}
	if pgErr.Code != expectedCode {
		t.Fatalf("expected SQLSTATE %s, got %s (constraint=%q message=%q)", expectedCode, pgErr.Code, pgErr.ConstraintName, pgErr.Message)
	}
	if expectedConstraint != "" && pgErr.ConstraintName != expectedConstraint {
		t.Fatalf("expected constraint %q, got %q (SQLSTATE=%s)", expectedConstraint, pgErr.ConstraintName, pgErr.Code)
	}
}

func TestPostgresStoreContract(t *testing.T) {
	adminURL := requireIsolatedTestDBURL(t)

	ctx := context.Background()
	adminStore, err := NewPostgresStore(ctx, adminURL)
	if err != nil {
		t.Fatalf("failed to connect postgres as admin: %v", err)
	}
	defer adminStore.Close()

	// Apply versioned migrations twice to prove schema_migrations skips already-applied steps cleanly.
	if err := adminStore.ApplyMigrations(ctx, migrations.All()); err != nil {
		t.Fatalf("first ApplyMigrations failed: %v", err)
	}
	if err := adminStore.ApplyMigrations(ctx, migrations.All()); err != nil {
		t.Fatalf("second ApplyMigrations (idempotency check) failed: %v", err)
	}

	// Dedicated test runtime role (never collides with demo's aegispay_app password).
	const testAppRole = "aegispay_test_app"
	testAppPass := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := adminStore.EnsureAppRole(ctx, testAppRole, testAppPass); err != nil {
		t.Fatalf("first EnsureAppRole failed: %v", err)
	}
	// Run EnsureAppRole a second time to verify ALTER ROLE works cleanly (Azure non-superuser compatible).
	if err := adminStore.EnsureAppRole(ctx, testAppRole, testAppPass); err != nil {
		t.Fatalf("second EnsureAppRole failed: %v", err)
	}

	appURL := replaceDBCredentials(t, adminURL, testAppRole, testAppPass)
	appStore, err := NewPostgresStore(ctx, appURL)
	if err != nil {
		t.Fatalf("failed to connect postgres as least-privilege role %s: %v", testAppRole, err)
	}
	defer appStore.Close()

	// Run full shared contract suite: adminStore seeds accounts, appStore executes all runtime operations.
	runLedgerContractSuite(t, adminStore, appStore)

	t.Run("AppRoleColumnGrantsAndRLSBlockAllTamperingWith42501", func(t *testing.T) {
		m1 := "priv-m1-" + uuid.NewString()[:8]
		m2 := "priv-m2-" + uuid.NewString()[:8]
		op1, set1, err := adminStore.SeedMerchant(ctx, m1, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed m1 failed: %v", err)
		}
		_, _, err = adminStore.SeedMerchant(ctx, m2, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed m2 failed: %v", err)
		}

		forbidden := []struct {
			name string
			sql  string
			args []any
		}{
			{"insert_accounts", `INSERT INTO accounts (id, merchant_id, account_type, currency, balance_cents) VALUES ($1, $2, 'OPERATING', 'EUR', 999999)`, []any{uuid.New(), m1}},
			{"update_account_merchant_id", `UPDATE accounts SET merchant_id = $1 WHERE id = $2`, []any{m2, op1}},
			{"update_account_currency", `UPDATE accounts SET currency = 'USD' WHERE id = $1`, []any{op1}},
			{"update_account_type", `UPDATE accounts SET account_type = 'SETTLEMENT' WHERE id = $1`, []any{op1}},
			{"update_system_treasury_balance_rls", `UPDATE accounts SET balance_cents = balance_cents - 100 WHERE id = $1`, []any{TreasuryAccountID("EUR")}},
			{"insert_unbacked_ledger_entry_rls", `INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount_cents, signed_amount_cents, currency) VALUES ($1, $2, $3, 'CREDIT', 500, 500, 'EUR')`, []any{uuid.New(), uuid.New(), set1}},
			{"delete_audit_events", `DELETE FROM audit_events`, nil},
			{"update_audit_events", `UPDATE audit_events SET action = 'tampered'`, nil},
			{"truncate_audit_events", `TRUNCATE TABLE audit_events`, nil},
			{"delete_payments", `DELETE FROM payments`, nil},
			{"update_payments", `UPDATE payments SET amount_cents = 1`, nil},
			{"truncate_payments", `TRUNCATE TABLE payments`, nil},
			{"delete_ledger_entries", `DELETE FROM ledger_entries`, nil},
			{"update_ledger_entries", `UPDATE ledger_entries SET amount_cents = 1`, nil},
			{"truncate_ledger_entries", `TRUNCATE TABLE ledger_entries`, nil},
			{"insert_funding_transactions", `INSERT INTO funding_transactions (id, merchant_id, treasury_account_id, destination_account_id, amount_cents, currency) VALUES ($1, $2, $3, $4, 100, 'EUR')`, []any{uuid.New(), m1, TreasuryAccountID("EUR"), op1}},
		}

		for _, tc := range forbidden {
			t.Run(tc.name, func(t *testing.T) {
				tx, err := appStore.pool.BeginTx(ctx, pgx.TxOptions{})
				if err != nil {
					t.Fatalf("begin tx failed: %v", err)
				}
				defer func() { _ = tx.Rollback(ctx) }()

				tag, execErr := tx.Exec(ctx, tc.sql, tc.args...)
				if tc.name == "update_system_treasury_balance_rls" {
					// RLS USING policy hides/blocks updating SYSTEM_TREASURY so RowsAffected MUST be 0 (or 42501).
					if execErr == nil && tag.RowsAffected() != 0 {
						t.Fatalf("RLS violation: updated %d SYSTEM_TREASURY rows as %s", tag.RowsAffected(), testAppRole)
					}
					return
				}
				assertPgSQLSTATE(t, execErr, "42501", "")
			})
		}
	})

	t.Run("CompositeForeignKeysEnforceBothSourceAndDestinationWith23503", func(t *testing.T) {
		mA := "fk-a-" + uuid.NewString()[:8]
		mB := "fk-b-" + uuid.NewString()[:8]
		opA, setA, err := adminStore.SeedMerchant(ctx, mA, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed mA failed: %v", err)
		}
		opB, setB, err := adminStore.SeedMerchant(ctx, mB, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed mB failed: %v", err)
		}

		// Destination belongs to another merchant -> 23503 on payments_destination_tenant_fk.
		tx1, _ := adminStore.pool.BeginTx(ctx, pgx.TxOptions{})
		defer func() { _ = tx1.Rollback(ctx) }()
		_, err = tx1.Exec(ctx, `
			INSERT INTO payments (id, merchant_id, idempotency_key, request_hash, source_account_id, destination_account_id, amount_cents, currency, status)
			VALUES ($1, $2, $3, 'hash', $4, $5, 100, 'EUR', 'POSTED')`,
			uuid.New(), mA, "fk-dst-"+uuid.NewString(), opA, setB,
		)
		assertPgSQLSTATE(t, err, "23503", "payments_destination_tenant_fk")

		// Source belongs to another merchant -> 23503 on payments_source_tenant_fk.
		tx2, _ := adminStore.pool.BeginTx(ctx, pgx.TxOptions{})
		defer func() { _ = tx2.Rollback(ctx) }()
		_, err = tx2.Exec(ctx, `
			INSERT INTO payments (id, merchant_id, idempotency_key, request_hash, source_account_id, destination_account_id, amount_cents, currency, status)
			VALUES ($1, $2, $3, 'hash', $4, $5, 100, 'EUR', 'POSTED')`,
			uuid.New(), mA, "fk-src-"+uuid.NewString(), opB, setA,
		)
		assertPgSQLSTATE(t, err, "23503", "payments_source_tenant_fk")
	})

	t.Run("DeferredTriggerEnforcesDoubleEntryWithCustomSQLSTATEP0002", func(t *testing.T) {
		mT := "trig-" + uuid.NewString()[:8]
		opT, _, err := adminStore.SeedMerchant(ctx, mT, 5_000, "EUR")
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
		assertPgSQLSTATE(t, tx.Commit(ctx), "P0002", "")
	})

	t.Run("LockTimeoutReturnsSQLSTATE55P03InsteadOfHanging", func(t *testing.T) {
		mL := "lock-" + uuid.NewString()[:8]
		opL, setL, err := adminStore.SeedMerchant(ctx, mL, 5_000, "EUR")
		if err != nil {
			t.Fatalf("seed mL failed: %v", err)
		}

		blockerTx, err := adminStore.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatalf("begin blocker tx failed: %v", err)
		}
		defer func() { _ = blockerTx.Rollback(ctx) }()

		var lockedID uuid.UUID
		if err := blockerTx.QueryRow(ctx, `SELECT id FROM accounts WHERE id = $1 FOR UPDATE`, opL).Scan(&lockedID); err != nil {
			t.Fatalf("acquire blocker lock failed: %v", err)
		}

		_, payErr := appStore.CreatePayment(ctx, mL, "lock-test-"+uuid.NewString(), CreatePaymentRequest{
			SourceAccountID:      opL,
			DestinationAccountID: setL,
			AmountCents:          100,
			Currency:             "EUR",
		})
		assertPgSQLSTATE(t, payErr, "55P03", "")
	})

	t.Run("PostgresReconcileLedgerDetectsRealSQLCorruption", func(t *testing.T) {
		mR := "recon-" + uuid.NewString()[:8]
		opR, setR, err := adminStore.SeedMerchant(ctx, mR, 10_000, "EUR")
		if err != nil {
			t.Fatalf("seed mR failed: %v", err)
		}

		// Inject a balanced pair of ledger entries WITHOUT any payment/funding row and matching account balance change,
		// then verify PostgresStore.ReconcileLedger catches OrphanLedgerTransactions == 1, and clean up afterward.
		ghostTx := uuid.New()
		tx, err := adminStore.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatalf("begin ghost tx failed: %v", err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount_cents, signed_amount_cents, currency)
			VALUES ($1, $2, $3, 'DEBIT', 50, -50, 'EUR'), ($4, $2, $5, 'CREDIT', 50, 50, 'EUR')`,
			uuid.New(), ghostTx, opR, uuid.New(), setR,
		)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert ghost legs failed: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents - 50 WHERE id = $1`, opR); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("debit opR failed: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents + 50 WHERE id = $1`, setR); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("credit setR failed: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit ghost tx failed: %v", err)
		}

		t.Cleanup(func() {
			cleanTx, err := adminStore.pool.BeginTx(context.Background(), pgx.TxOptions{})
			if err == nil {
				_, _ = cleanTx.Exec(context.Background(), `SET CONSTRAINTS trg_verify_ledger_tx_balance DEFERRED`)
				_, _ = cleanTx.Exec(context.Background(), `DELETE FROM ledger_entries WHERE transaction_id = $1`, ghostTx)
				_, _ = cleanTx.Exec(context.Background(), `UPDATE accounts SET balance_cents = balance_cents + 50 WHERE id = $1`, opR)
				_, _ = cleanTx.Exec(context.Background(), `UPDATE accounts SET balance_cents = balance_cents - 50 WHERE id = $1`, setR)
				_ = cleanTx.Commit(context.Background())
			}
		})

		report, err := appStore.ReconcileLedger(ctx)
		if err != nil {
			t.Fatalf("ReconcileLedger failed: %v", err)
		}
		if report.OK() || report.OrphanLedgerTransactions < 1 {
			t.Fatalf("expected PostgreSQL ReconcileLedger to catch orphan ledger tx, got %+v", report)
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
