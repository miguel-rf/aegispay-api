package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/miguel-rf/aegispay-api/migrations"
)

var validPGIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{1,62}$`)

// PostgresStore implements Store and administrative Seeder using PostgreSQL ACID transactions,
// row locks, advisory locks, column-level role isolation, RLS, and bounded query timeouts.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore connects a pooled PostgreSQL client with lock_timeout and statement_timeout guardrails.
func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 15
	cfg.MinConns = 2
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "3000ms"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000ms"

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &PostgresStore{pool: pool}, nil
}

// Close releases all pooled database connections.
func (s *PostgresStore) Close() {
	s.pool.Close()
}

// ApplyMigrations applies each versioned SQL migration exactly once, tracked in schema_migrations
// and serialized via a session advisory lock so live traffic and concurrent startups never collide.
func (s *PostgresStore) ApplyMigrations(ctx context.Context, list []migrations.Migration) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended('aegispay:schema_migrate', 0))`); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended('aegispay:schema_migrate', 0))`)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}

	for _, m := range list {
		var alreadyApplied bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, m.Version).Scan(&alreadyApplied); err != nil {
			return fmt.Errorf("check migration %s: %w", m.Version, err)
		}
		if alreadyApplied {
			continue
		}

		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.Version, err)
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", m.Version, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, m.Version); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", m.Version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.Version, err)
		}
	}
	return nil
}

// EnsureAppRole creates or updates a least-privilege non-owner runtime role compatible with managed
// PostgreSQL administrators (such as Azure PostgreSQL Flexible Server without SUPERUSER).
// Grants ONLY SELECT + UPDATE(balance_cents) on accounts (no INSERT, no owner/currency edits),
// SELECT + INSERT on payments/ledger_entries/audit_events (subject to RLS), and SELECT on funding_transactions.
func (s *PostgresStore) EnsureAppRole(ctx context.Context, roleName, rolePassword string) error {
	if !validPGIdentifier.MatchString(roleName) {
		return fmt.Errorf("invalid postgres role identifier: %q", roleName)
	}
	if len(rolePassword) < 12 {
		return errors.New("app database role password must be at least 12 characters")
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin role setup tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('aegispay:role_setup', 0))`); err != nil {
		return fmt.Errorf("acquire role setup lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('aegispay.app_role', $1, true), set_config('aegispay.app_pw', $2, true)`, roleName, rolePassword); err != nil {
		return fmt.Errorf("set role parameters: %w", err)
	}

	const roleSQL = `
DO $$
DECLARE
    r TEXT := current_setting('aegispay.app_role');
    pw TEXT := current_setting('aegispay.app_pw');
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
        EXECUTE format('CREATE ROLE %I LOGIN NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD %L', r, pw);
    ELSE
        EXECUTE format('ALTER ROLE %I LOGIN PASSWORD %L', r, pw);
    END IF;

    REVOKE ALL ON SCHEMA public FROM PUBLIC;
    EXECUTE format('GRANT USAGE ON SCHEMA public TO %I', r);
    EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA public FROM %I', r);
    EXECUTE format('GRANT SELECT, UPDATE (balance_cents) ON TABLE accounts TO %I', r);
    EXECUTE format('GRANT SELECT, INSERT ON TABLE payments, ledger_entries, audit_events TO %I', r);
    EXECUTE format('GRANT SELECT ON TABLE funding_transactions TO %I', r);
END
$$;`

	if _, err := tx.Exec(ctx, roleSQL); err != nil {
		return fmt.Errorf("configure least-privilege app role: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit role setup tx: %w", err)
	}
	return nil
}

func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// SeedMerchant must be executed by the administrative/migration role (owner of tables),
// not by the least-privilege runtime role aegispay_app.
func (s *PostgresStore) SeedMerchant(ctx context.Context, merchantID string, initialBalanceCents int64, currency string) (uuid.UUID, uuid.UUID, error) {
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

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("begin seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "seed:"+merchantID+":"+currency); err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("acquire seed lock: %w", err)
	}

	rows, err := tx.Query(ctx,
		`SELECT id, account_type FROM accounts WHERE merchant_id = $1 AND currency = $2`,
		merchantID, currency,
	)
	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("query existing accounts: %w", err)
	}
	var existingOp, existingSet uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var accType string
		if err := rows.Scan(&id, &accType); err != nil {
			rows.Close()
			return uuid.Nil, uuid.Nil, err
		}
		if accType == AccountTypeOperating {
			existingOp = id
		}
		if accType == AccountTypeSettlement {
			existingSet = id
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if existingOp != uuid.Nil && existingSet != uuid.Nil {
		return existingOp, existingSet, nil
	}

	treasuryID := TreasuryAccountID(currency)
	if _, err := tx.Exec(ctx, `
		INSERT INTO accounts (id, merchant_id, account_type, currency, balance_cents)
		VALUES ($1, $2, $3, $4, 0)
		ON CONFLICT (id) DO NOTHING`,
		treasuryID, ReservedMerchantID, AccountTypeSystemTreasury, currency,
	); err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("ensure treasury account: %w", err)
	}

	opID := uuid.New()
	setID := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO accounts (id, merchant_id, account_type, currency, balance_cents)
		VALUES ($1, $2, $3, $4, 0), ($5, $2, $6, $4, 0)`,
		opID, merchantID, AccountTypeOperating, currency,
		setID, AccountTypeSettlement,
	); err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("insert merchant accounts: %w", err)
	}

	if initialBalanceCents > 0 {
		txID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO funding_transactions (id, merchant_id, treasury_account_id, destination_account_id, amount_cents, currency)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			txID, merchantID, treasuryID, opID, initialBalanceCents, currency,
		); err != nil {
			return uuid.Nil, uuid.Nil, fmt.Errorf("insert funding transaction: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents - $1 WHERE id = $2`, initialBalanceCents, treasuryID); err != nil {
			return uuid.Nil, uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2`, initialBalanceCents, opID); err != nil {
			return uuid.Nil, uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount_cents, signed_amount_cents, currency)
			VALUES ($1, $2, $3, $4, $5, $6, $7), ($8, $2, $9, $10, $5, $11, $7)`,
			uuid.New(), txID, treasuryID, DirectionDebit, initialBalanceCents, -initialBalanceCents, currency,
			uuid.New(), opID, DirectionCredit, initialBalanceCents,
		); err != nil {
			return uuid.Nil, uuid.Nil, err
		}
	}

	meta, err := json.Marshal(map[string]any{
		"initial_balance_cents": initialBalanceCents,
		"currency":              currency,
	})
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_events (id, merchant_id, actor, action, resource_type, resource_id, metadata)
		VALUES ($1, $2, 'system:seed', 'merchant.seeded', 'account', $3, $4)`,
		uuid.New(), merchantID, opID.String(), meta,
	); err != nil {
		return uuid.Nil, uuid.Nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("commit seed tx: %w", err)
	}
	return opID, setID, nil
}

func (s *PostgresStore) ListAccounts(ctx context.Context, merchantID string) ([]Account, error) {
	if IsReservedMerchant(merchantID) {
		return []Account{}, nil
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, merchant_id, account_type, TRIM(currency), balance_cents, created_at
		FROM accounts
		WHERE merchant_id = $1
		  AND account_type <> 'SYSTEM_TREASURY'
		ORDER BY id ASC`,
		merchantID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	accounts := make([]Account, 0)
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.ID, &a.MerchantID, &a.AccountType, &a.Currency, &a.BalanceCents, &a.CreatedAt); err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	return accounts, rows.Err()
}

func (s *PostgresStore) CreatePayment(ctx context.Context, merchantID, idempotencyKey string, req CreatePaymentRequest) (*PaymentResult, error) {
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

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin payment tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize concurrent retries sharing the same (merchant, idempotency_key).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, merchantID+":"+cleanKey); err != nil {
		return nil, fmt.Errorf("acquire idempotency lock: %w", err)
	}

	var existing Payment
	err = tx.QueryRow(ctx, `
		SELECT id, merchant_id, idempotency_key, request_hash, source_account_id,
		       destination_account_id, amount_cents, TRIM(currency), status, reference, created_at
		FROM payments
		WHERE merchant_id = $1 AND idempotency_key = $2`,
		merchantID, cleanKey,
	).Scan(
		&existing.ID,
		&existing.MerchantID,
		&existing.IdempotencyKey,
		&existing.RequestHash,
		&existing.SourceAccountID,
		&existing.DestinationAccountID,
		&existing.AmountCents,
		&existing.Currency,
		&existing.Status,
		&existing.Reference,
		&existing.CreatedAt,
	)
	if err == nil {
		if existing.RequestHash != reqHash {
			return nil, ErrIdempotencyConflict
		}
		return &PaymentResult{Payment: existing, Replayed: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("lookup idempotent payment: %w", err)
	}

	// Lock only accounts owned by merchantID (excluding SYSTEM_TREASURY) in deterministic UUID order.
	rows, err := tx.Query(ctx, `
		SELECT id, merchant_id, account_type, TRIM(currency), balance_cents, created_at
		FROM accounts
		WHERE id IN ($1, $2)
		  AND merchant_id = $3
		  AND account_type <> 'SYSTEM_TREASURY'
		ORDER BY id ASC
		FOR UPDATE`,
		req.SourceAccountID, req.DestinationAccountID, merchantID,
	)
	if err != nil {
		return nil, fmt.Errorf("lock accounts: %w", err)
	}
	locked := make(map[uuid.UUID]Account, 2)
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.ID, &a.MerchantID, &a.AccountType, &a.Currency, &a.BalanceCents, &a.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		locked[a.ID] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	src, okSrc := locked[req.SourceAccountID]
	dst, okDst := locked[req.DestinationAccountID]
	if !okSrc || !okDst {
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

	paymentID := uuid.New()
	var createdAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO payments (
			id, merchant_id, idempotency_key, request_hash,
			source_account_id, destination_account_id, amount_cents, currency, status, reference
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING created_at`,
		paymentID, merchantID, cleanKey, reqHash,
		src.ID, dst.ID, req.AmountCents, req.Currency, PaymentStatusPosted, req.Reference,
	).Scan(&createdAt)
	if err != nil {
		return nil, fmt.Errorf("insert payment: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents - $1 WHERE id = $2 AND merchant_id = $3`, req.AmountCents, src.ID, merchantID); err != nil {
		return nil, fmt.Errorf("debit source account: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2 AND merchant_id = $3`, req.AmountCents, dst.ID, merchantID); err != nil {
		return nil, fmt.Errorf("credit destination account: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount_cents, signed_amount_cents, currency)
		VALUES ($1, $2, $3, $4, $5, $6, $7), ($8, $2, $9, $10, $5, $11, $7)`,
		uuid.New(), paymentID, src.ID, DirectionDebit, req.AmountCents, -req.AmountCents, req.Currency,
		uuid.New(), dst.ID, DirectionCredit, req.AmountCents,
	); err != nil {
		return nil, fmt.Errorf("insert double-entry legs: %w", err)
	}

	meta, err := json.Marshal(map[string]any{
		"source_account_id":      src.ID.String(),
		"destination_account_id": dst.ID.String(),
		"amount_cents":           req.AmountCents,
		"currency":               req.Currency,
	})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_events (id, merchant_id, actor, action, resource_type, resource_id, idempotency_key, metadata)
		VALUES ($1, $2, $3, 'payment.posted', 'payment', $4, $5, $6)`,
		uuid.New(), merchantID, "merchant:"+merchantID, paymentID.String(), cleanKey, meta,
	); err != nil {
		return nil, fmt.Errorf("insert audit event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit payment tx: %w", err)
	}

	return &PaymentResult{
		Payment: Payment{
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
			CreatedAt:            createdAt,
		},
		Replayed: false,
	}, nil
}

func (s *PostgresStore) GetPayment(ctx context.Context, merchantID string, paymentID uuid.UUID) (*Payment, error) {
	if IsReservedMerchant(merchantID) {
		return nil, ErrNotFound
	}

	var p Payment
	err := s.pool.QueryRow(ctx, `
		SELECT id, merchant_id, idempotency_key, request_hash, source_account_id,
		       destination_account_id, amount_cents, TRIM(currency), status, reference, created_at
		FROM payments
		WHERE id = $1 AND merchant_id = $2`,
		paymentID, merchantID,
	).Scan(
		&p.ID,
		&p.MerchantID,
		&p.IdempotencyKey,
		&p.RequestHash,
		&p.SourceAccountID,
		&p.DestinationAccountID,
		&p.AmountCents,
		&p.Currency,
		&p.Status,
		&p.Reference,
		&p.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *PostgresStore) ListAuditEvents(ctx context.Context, merchantID string, limit, offset int) ([]AuditEvent, error) {
	limit, offset = NormalizePagination(limit, offset)

	rows, err := s.pool.Query(ctx, `
		SELECT id, merchant_id, actor, action, resource_type, resource_id, idempotency_key, metadata, created_at
		FROM audit_events
		WHERE merchant_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT $2 OFFSET $3`,
		merchantID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := make([]AuditEvent, 0)
	for rows.Next() {
		var ev AuditEvent
		var rawMeta []byte
		if err := rows.Scan(
			&ev.ID,
			&ev.MerchantID,
			&ev.Actor,
			&ev.Action,
			&ev.ResourceType,
			&ev.ResourceID,
			&ev.IdempotencyKey,
			&rawMeta,
			&ev.CreatedAt,
		); err != nil {
			return nil, err
		}
		if len(rawMeta) > 0 {
			if !json.Valid(rawMeta) {
				return nil, fmt.Errorf("invalid audit event metadata JSON for event %s", ev.ID)
			}
			ev.Metadata = cloneRawJSON(json.RawMessage(rawMeta))
		} else {
			ev.Metadata = json.RawMessage(`{}`)
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

// ReconcileLedger executes all 6 accounting, origin, currency, balance, and audit checks
// inside a single REPEATABLE READ READ ONLY snapshot with a dedicated 30s statement_timeout.
func (s *PostgresStore) ReconcileLedger(ctx context.Context) (*ReconciliationReport, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin reconciliation snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '30000ms'`); err != nil {
		return nil, fmt.Errorf("set reconciliation timeout: %w", err)
	}

	report := &ReconciliationReport{}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT transaction_id, currency
			FROM ledger_entries
			GROUP BY transaction_id, currency
			HAVING COUNT(*) <> 2
			    OR COUNT(*) FILTER (WHERE direction = 'DEBIT') <> 1
			    OR COUNT(*) FILTER (WHERE direction = 'CREDIT') <> 1
			    OR SUM(signed_amount_cents) <> 0
		) AS unbalanced`).Scan(&report.UnbalancedTransactions); err != nil {
		return nil, fmt.Errorf("reconcile transactions: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM payments p
		WHERE NOT EXISTS (
			SELECT 1 FROM ledger_entries d
			WHERE d.transaction_id = p.id
			  AND d.account_id = p.source_account_id
			  AND d.direction = 'DEBIT'
			  AND d.amount_cents = p.amount_cents
			  AND d.currency = p.currency
		) OR NOT EXISTS (
			SELECT 1 FROM ledger_entries c
			WHERE c.transaction_id = p.id
			  AND c.account_id = p.destination_account_id
			  AND c.direction = 'CREDIT'
			  AND c.amount_cents = p.amount_cents
			  AND c.currency = p.currency
		) OR (
			SELECT COUNT(*) FROM ledger_entries l WHERE l.transaction_id = p.id
		) <> 2`).Scan(&report.OrphanOrMismatchedPayments); err != nil {
		return nil, fmt.Errorf("reconcile payments: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT DISTINCT le.transaction_id
			FROM ledger_entries le
			LEFT JOIN payments p ON p.id = le.transaction_id
			LEFT JOIN funding_transactions f ON f.id = le.transaction_id
			WHERE p.id IS NULL AND f.id IS NULL
		) AS orphan_entries`).Scan(&report.OrphanLedgerTransactions); err != nil {
		return nil, fmt.Errorf("reconcile entry origins: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM ledger_entries le
		JOIN accounts a ON a.id = le.account_id
		WHERE le.currency <> a.currency`).Scan(&report.CurrencyMismatches); err != nil {
		return nil, fmt.Errorf("reconcile currencies: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM accounts a
		LEFT JOIN (
			SELECT account_id, SUM(signed_amount_cents) AS computed_balance
			FROM ledger_entries
			GROUP BY account_id
		) le ON le.account_id = a.id
		WHERE a.balance_cents <> COALESCE(le.computed_balance, 0)`).Scan(&report.AccountBalanceMismatches); err != nil {
		return nil, fmt.Errorf("reconcile account balances: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM payments p
		WHERE (
			SELECT COUNT(*)
			FROM audit_events ae
			WHERE ae.action = 'payment.posted'
			  AND ae.merchant_id = p.merchant_id
			  AND ae.resource_id = p.id::text
		) <> 1`).Scan(&report.AuditEventMismatches); err != nil {
		return nil, fmt.Errorf("reconcile audit events: %w", err)
	}

	return report, nil
}
