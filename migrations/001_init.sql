-- AegisPay PostgreSQL Schema (Double-Entry Ledger + Composite Tenant FKs + Deferred Trigger + Append-Only Audit)
-- All monetary amounts are stored as BIGINT minor units (cents) — never floating point.

CREATE TABLE IF NOT EXISTS accounts (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('SYSTEM_TREASURY', 'OPERATING', 'SETTLEMENT')),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    balance_cents BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Reserve merchant_id='SYSTEM' exclusively for SYSTEM_TREASURY accounts.
    CONSTRAINT accounts_system_reserved CHECK (
        (account_type = 'SYSTEM_TREASURY' AND merchant_id = 'SYSTEM') OR
        (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM')
    ),
    -- System treasury may hold negative balancing equity; merchant accounts cannot go below zero.
    CONSTRAINT accounts_non_negative_merchant_balance CHECK (
        account_type = 'SYSTEM_TREASURY' OR balance_cents >= 0
    ),
    -- Enables composite foreign keys enforcing tenant ownership at the database layer.
    CONSTRAINT accounts_id_merchant_uniq UNIQUE (id, merchant_id)
);

CREATE INDEX IF NOT EXISTS idx_accounts_merchant_id ON accounts (merchant_id);

CREATE TABLE IF NOT EXISTS payments (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL CHECK (merchant_id <> 'SYSTEM'),
    idempotency_key TEXT NOT NULL CHECK (char_length(idempotency_key) BETWEEN 1 AND 128),
    request_hash TEXT NOT NULL,
    source_account_id UUID NOT NULL,
    destination_account_id UUID NOT NULL,
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    status TEXT NOT NULL CHECK (status IN ('POSTED')),
    reference TEXT NOT NULL DEFAULT '' CHECK (char_length(reference) <= 128),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT payments_distinct_accounts CHECK (source_account_id <> destination_account_id),
    CONSTRAINT payments_merchant_idempotency_uniq UNIQUE (merchant_id, idempotency_key),
    -- Composite foreign keys guarantee at schema level that both accounts belong to merchant_id (never foreign or SYSTEM).
    CONSTRAINT payments_source_tenant_fk FOREIGN KEY (source_account_id, merchant_id) REFERENCES accounts (id, merchant_id),
    CONSTRAINT payments_destination_tenant_fk FOREIGN KEY (destination_account_id, merchant_id) REFERENCES accounts (id, merchant_id)
);

CREATE INDEX IF NOT EXISTS idx_payments_merchant_id ON payments (merchant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id UUID PRIMARY KEY,
    transaction_id UUID NOT NULL,
    account_id UUID NOT NULL REFERENCES accounts (id),
    direction TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    signed_amount_cents BIGINT NOT NULL CHECK (
        (direction = 'DEBIT' AND signed_amount_cents = -amount_cents) OR
        (direction = 'CREDIT' AND signed_amount_cents = amount_cents)
    ),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_tx ON ledger_entries (transaction_id, currency);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_account ON ledger_entries (account_id, created_at DESC);

-- Deferred constraint trigger enforcing double-entry balance per (transaction_id, currency) at COMMIT time.
CREATE OR REPLACE FUNCTION verify_ledger_tx_balance() RETURNS TRIGGER AS $$
DECLARE
    v_tx_id UUID;
    v_currency CHAR(3);
    v_count INTEGER;
    v_debits INTEGER;
    v_credits INTEGER;
    v_sum BIGINT;
BEGIN
    v_tx_id := COALESCE(NEW.transaction_id, OLD.transaction_id);
    v_currency := COALESCE(NEW.currency, OLD.currency);

    SELECT
        COUNT(*),
        COUNT(*) FILTER (WHERE direction = 'DEBIT'),
        COUNT(*) FILTER (WHERE direction = 'CREDIT'),
        COALESCE(SUM(signed_amount_cents), 0)
    INTO v_count, v_debits, v_credits, v_sum
    FROM ledger_entries
    WHERE transaction_id = v_tx_id
      AND currency = v_currency;

    IF v_count <> 2 OR v_debits <> 1 OR v_credits <> 1 OR v_sum <> 0 THEN
        RAISE EXCEPTION 'double-entry invariant violated for tx % (%): count=% debits=% credits=% sum=%',
            v_tx_id, TRIM(v_currency), v_count, v_debits, v_credits, v_sum;
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_verify_ledger_tx_balance ON ledger_entries;
CREATE CONSTRAINT TRIGGER trg_verify_ledger_tx_balance
AFTER INSERT OR UPDATE OR DELETE ON ledger_entries
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION verify_ledger_tx_balance();

-- Transactional audit log (runtime role aegispay_app only receives SELECT + INSERT; no UPDATE/DELETE/TRUNCATE).
CREATE TABLE IF NOT EXISTS audit_events (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL DEFAULT '',
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_audit_events_merchant ON audit_events (merchant_id, created_at DESC, id DESC);
