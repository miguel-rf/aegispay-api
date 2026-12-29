package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore implements Store using PostgreSQL ACID transactions, row locks, and advisory locks.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore connects a connection pool and verifies database reachability.
func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 15
	cfg.MinConns = 2
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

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

// ApplySchema executes the idempotent SQL DDL migration statements.
func (s *PostgresStore) ApplySchema(ctx context.Context, schemaSQL string) error {
	_, err := s.pool.Exec(ctx, schemaSQL)
	if err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *PostgresStore) SeedMerchant(ctx context.Context, merchantID string, initialBalanceCents int64, currency string) (uuid.UUID, uuid.UUID, error) {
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

	treasuryID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("aegispay-treasury-"+currency))
	if _, err := tx.Exec(ctx, `
		INSERT INTO accounts (id, merchant_id, account_type, currency, balance_cents)
		VALUES ($1, 'SYSTEM', $2, $3, 0)
		ON CONFLICT (id) DO NOTHING`,
		treasuryID, AccountTypeSystemTreasury, currency,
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
	rows, err := s.pool.Query(ctx, `
		SELECT id, merchant_id, account_type, TRIM(currency), balance_cents, created_at
		FROM accounts
		WHERE merchant_id = $1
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
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return nil, ErrMissingIdempotencyKey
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
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, merchantID+":"+idempotencyKey); err != nil {
		return nil, fmt.Errorf("acquire idempotency lock: %w", err)
	}

	var existing Payment
	err = tx.QueryRow(ctx, `
		SELECT id, merchant_id, idempotency_key, request_hash, source_account_id,
		       destination_account_id, amount_cents, TRIM(currency), status, reference, created_at
		FROM payments
		WHERE merchant_id = $1 AND idempotency_key = $2`,
		merchantID, idempotencyKey,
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

	// Lock source and destination rows in deterministic order to prevent deadlocks.
	rows, err := tx.Query(ctx, `
		SELECT id, merchant_id, account_type, TRIM(currency), balance_cents, created_at
		FROM accounts
		WHERE id IN ($1, $2)
		ORDER BY id ASC
		FOR UPDATE`,
		req.SourceAccountID, req.DestinationAccountID,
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
	// Anti-BOLA (OWASP API1:2023): merchant can only debit its own accounts.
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

	paymentID := uuid.New()
	var createdAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO payments (
			id, merchant_id, idempotency_key, request_hash,
			source_account_id, destination_account_id, amount_cents, currency, status, reference
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING created_at`,
		paymentID, merchantID, idempotencyKey, reqHash,
		src.ID, dst.ID, req.AmountCents, req.Currency, PaymentStatusPosted, req.Reference,
	).Scan(&createdAt)
	if err != nil {
		return nil, fmt.Errorf("insert payment: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents - $1 WHERE id = $2`, req.AmountCents, src.ID); err != nil {
		return nil, fmt.Errorf("debit source account: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2`, req.AmountCents, dst.ID); err != nil {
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
		uuid.New(), merchantID, "merchant:"+merchantID, paymentID.String(), idempotencyKey, meta,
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
			IdempotencyKey:       idempotencyKey,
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

func (s *PostgresStore) ListAuditEvents(ctx context.Context, merchantID string) ([]AuditEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, merchant_id, actor, action, resource_type, resource_id, idempotency_key, metadata, created_at
		FROM audit_events
		WHERE merchant_id = $1
		ORDER BY created_at ASC`,
		merchantID,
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
			_ = json.Unmarshal(rawMeta, &ev.Metadata)
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

func (s *PostgresStore) VerifyDoubleEntryInvariant(ctx context.Context) (int64, error) {
	var sum int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(signed_amount_cents), 0) FROM ledger_entries`).Scan(&sum); err != nil {
		return 0, err
	}
	return sum, nil
}
