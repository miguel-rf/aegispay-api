-- Migration 001: Initial AegisPay Double-Entry Ledger Schema
-- All monetary amounts are stored as BIGINT minor units (cents) — never floating point.

CREATE TABLE IF NOT EXISTS accounts (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('SYSTEM_TREASURY', 'OPERATING', 'SETTLEMENT')),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    balance_cents BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT accounts_system_reserved CHECK (
        (account_type = 'SYSTEM_TREASURY' AND merchant_id = 'SYSTEM') OR
        (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM')
    ),
    CONSTRAINT accounts_non_negative_merchant_balance CHECK (
        account_type = 'SYSTEM_TREASURY' OR balance_cents >= 0
    ),
    CONSTRAINT accounts_id_merchant_uniq UNIQUE (id, merchant_id),
    CONSTRAINT accounts_id_currency_uniq UNIQUE (id, currency)
);

CREATE INDEX IF NOT EXISTS idx_accounts_merchant_id ON accounts (merchant_id);

CREATE TABLE IF NOT EXISTS funding_transactions (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL CHECK (merchant_id <> 'SYSTEM'),
    treasury_account_id UUID NOT NULL REFERENCES accounts (id),
    destination_account_id UUID NOT NULL,
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT funding_destination_tenant_fk FOREIGN KEY (destination_account_id, merchant_id) REFERENCES accounts (id, merchant_id),
    CONSTRAINT funding_destination_currency_fk FOREIGN KEY (destination_account_id, currency) REFERENCES accounts (id, currency)
);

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
    CONSTRAINT payments_source_tenant_fk FOREIGN KEY (source_account_id, merchant_id) REFERENCES accounts (id, merchant_id),
    CONSTRAINT payments_destination_tenant_fk FOREIGN KEY (destination_account_id, merchant_id) REFERENCES accounts (id, merchant_id),
    CONSTRAINT payments_source_currency_fk FOREIGN KEY (source_account_id, currency) REFERENCES accounts (id, currency),
    CONSTRAINT payments_destination_currency_fk FOREIGN KEY (destination_account_id, currency) REFERENCES accounts (id, currency)
);

CREATE INDEX IF NOT EXISTS idx_payments_merchant_id ON payments (merchant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id UUID PRIMARY KEY,
    transaction_id UUID NOT NULL,
    account_id UUID NOT NULL,
    direction TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    signed_amount_cents BIGINT NOT NULL CHECK (
        (direction = 'DEBIT' AND signed_amount_cents = -amount_cents) OR
        (direction = 'CREDIT' AND signed_amount_cents = amount_cents)
    ),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ledger_entries_account_currency_fk FOREIGN KEY (account_id, currency) REFERENCES accounts (id, currency)
);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_tx ON ledger_entries (transaction_id, currency);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_account ON ledger_entries (account_id, created_at DESC);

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
CREATE INDEX IF NOT EXISTS idx_audit_events_payment_lookup ON audit_events (action, merchant_id, resource_id);
