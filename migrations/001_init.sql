-- Migration 001: Baseline AegisPay Double-Entry Ledger Schema (compatible with legacy v0/v1 volumes)
-- All monetary amounts are stored as BIGINT minor units (cents) — never floating point.
-- Additive constraints, funding_transactions, backfill, deferred triggers, and RLS live in 002_hardening.sql
-- so pre-existing volumes upgrade cleanly without data loss.

CREATE TABLE IF NOT EXISTS accounts (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('SYSTEM_TREASURY', 'OPERATING', 'SETTLEMENT')),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    balance_cents BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT accounts_non_negative_merchant_balance CHECK (
        account_type = 'SYSTEM_TREASURY' OR balance_cents >= 0
    )
);

CREATE INDEX IF NOT EXISTS idx_accounts_merchant_id ON accounts (merchant_id);

CREATE TABLE IF NOT EXISTS payments (
    id UUID PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL CHECK (char_length(idempotency_key) BETWEEN 1 AND 128),
    request_hash TEXT NOT NULL,
    source_account_id UUID NOT NULL REFERENCES accounts (id),
    destination_account_id UUID NOT NULL REFERENCES accounts (id),
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    currency CHAR(3) NOT NULL CHECK (currency = UPPER(currency)),
    status TEXT NOT NULL CHECK (status IN ('POSTED')),
    reference TEXT NOT NULL DEFAULT '' CHECK (char_length(reference) <= 128),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT payments_distinct_accounts CHECK (source_account_id <> destination_account_id),
    CONSTRAINT payments_merchant_idempotency_uniq UNIQUE (merchant_id, idempotency_key)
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
