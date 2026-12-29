-- Migration 002: Upgrade-safe composite FKs, funding_transactions + legacy backfill,
-- Deferred Double-Entry Trigger (SQLSTATE P0002), and Row-Level Security (RLS).

-- 1) Ensure prerequisite UNIQUE and CHECK constraints exist BEFORE adding composite FKs or funding_transactions.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_system_reserved') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_system_reserved CHECK (
            (account_type = 'SYSTEM_TREASURY' AND merchant_id = 'SYSTEM') OR
            (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_id_merchant_uniq') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_id_merchant_uniq UNIQUE (id, merchant_id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_id_currency_uniq') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_id_currency_uniq UNIQUE (id, currency);
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_merchant_not_system') THEN
        ALTER TABLE payments ADD CONSTRAINT payments_merchant_not_system CHECK (merchant_id <> 'SYSTEM');
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_source_tenant_fk') THEN
        ALTER TABLE payments ADD CONSTRAINT payments_source_tenant_fk
            FOREIGN KEY (source_account_id, merchant_id) REFERENCES accounts (id, merchant_id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_destination_tenant_fk') THEN
        ALTER TABLE payments ADD CONSTRAINT payments_destination_tenant_fk
            FOREIGN KEY (destination_account_id, merchant_id) REFERENCES accounts (id, merchant_id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_source_currency_fk') THEN
        ALTER TABLE payments ADD CONSTRAINT payments_source_currency_fk
            FOREIGN KEY (source_account_id, currency) REFERENCES accounts (id, currency);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'payments_destination_currency_fk') THEN
        ALTER TABLE payments ADD CONSTRAINT payments_destination_currency_fk
            FOREIGN KEY (destination_account_id, currency) REFERENCES accounts (id, currency);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ledger_entries_account_currency_fk') THEN
        ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_account_currency_fk
            FOREIGN KEY (account_id, currency) REFERENCES accounts (id, currency);
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_audit_events_payment_lookup
    ON audit_events (action, merchant_id, resource_id);

-- 2) Administrative funding_transactions table (safe now that accounts(id, merchant_id) and accounts(id, currency) exist).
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

-- 3) Idempotent backfill of pre-existing treasury funding ledger pairs from legacy volumes so ReconcileLedger passes cleanly.
INSERT INTO funding_transactions (id, merchant_id, treasury_account_id, destination_account_id, amount_cents, currency, created_at)
SELECT
    d.transaction_id,
    dst.merchant_id,
    src.id,
    dst.id,
    d.amount_cents,
    d.currency,
    LEAST(d.created_at, c.created_at)
FROM ledger_entries d
JOIN accounts src
  ON src.id = d.account_id
 AND src.account_type = 'SYSTEM_TREASURY'
JOIN ledger_entries c
  ON c.transaction_id = d.transaction_id
 AND c.currency = d.currency
 AND c.direction = 'CREDIT'
 AND c.amount_cents = d.amount_cents
JOIN accounts dst
  ON dst.id = c.account_id
 AND dst.account_type <> 'SYSTEM_TREASURY'
LEFT JOIN payments p
  ON p.id = d.transaction_id
WHERE d.direction = 'DEBIT'
  AND p.id IS NULL
ON CONFLICT (id) DO NOTHING;

-- 4) Deferred constraint trigger enforcing per-(transaction_id, currency) balance on INSERT, UPDATE, and DELETE.
-- Uses explicit SQLSTATE 'P0002' so callers and tests can assert the exact trigger violation reason.
CREATE OR REPLACE FUNCTION verify_ledger_tx_balance() RETURNS TRIGGER AS $$
DECLARE
    v_count INTEGER;
    v_debits INTEGER;
    v_credits INTEGER;
    v_sum BIGINT;
BEGIN
    -- On UPDATE/DELETE check the previous (transaction_id, currency) group if it changed or was removed.
    IF TG_OP = 'DELETE' OR (TG_OP = 'UPDATE' AND (OLD.transaction_id <> NEW.transaction_id OR OLD.currency <> NEW.currency)) THEN
        SELECT
            COUNT(*),
            COUNT(*) FILTER (WHERE direction = 'DEBIT'),
            COUNT(*) FILTER (WHERE direction = 'CREDIT'),
            COALESCE(SUM(signed_amount_cents), 0)
        INTO v_count, v_debits, v_credits, v_sum
        FROM ledger_entries
        WHERE transaction_id = OLD.transaction_id
          AND currency = OLD.currency;

        IF v_count = 0 THEN
            IF EXISTS (SELECT 1 FROM payments WHERE id = OLD.transaction_id) THEN
                RAISE EXCEPTION USING
                    ERRCODE = 'P0002',
                    MESSAGE = format('double-entry invariant violated: all ledger legs removed for posted payment %s (%s)',
                        OLD.transaction_id, TRIM(OLD.currency));
            END IF;
        ELSIF v_count <> 2 OR v_debits <> 1 OR v_credits <> 1 OR v_sum <> 0 THEN
            RAISE EXCEPTION USING
                ERRCODE = 'P0002',
                MESSAGE = format('double-entry invariant violated for tx %s (%s): count=%s debits=%s credits=%s sum=%s',
                    OLD.transaction_id, TRIM(OLD.currency), v_count, v_debits, v_credits, v_sum);
        END IF;
    END IF;

    IF TG_OP = 'INSERT' OR TG_OP = 'UPDATE' THEN
        SELECT
            COUNT(*),
            COUNT(*) FILTER (WHERE direction = 'DEBIT'),
            COUNT(*) FILTER (WHERE direction = 'CREDIT'),
            COALESCE(SUM(signed_amount_cents), 0)
        INTO v_count, v_debits, v_credits, v_sum
        FROM ledger_entries
        WHERE transaction_id = NEW.transaction_id
          AND currency = NEW.currency;

        IF v_count <> 2 OR v_debits <> 1 OR v_credits <> 1 OR v_sum <> 0 THEN
            RAISE EXCEPTION USING
                ERRCODE = 'P0002',
                MESSAGE = format('double-entry invariant violated for tx %s (%s): count=%s debits=%s credits=%s sum=%s',
                    NEW.transaction_id, TRIM(NEW.currency), v_count, v_debits, v_credits, v_sum);
        END IF;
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

-- 5) Row-Level Security (RLS) applies to non-owner runtime roles (aegispay_app); table owner (aegispay_admin) bypasses for migrations/seeding.
ALTER TABLE accounts ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS accounts_select_all ON accounts;
CREATE POLICY accounts_select_all ON accounts
FOR SELECT
USING (true);

DROP POLICY IF EXISTS accounts_update_merchant_only ON accounts;
CREATE POLICY accounts_update_merchant_only ON accounts
FOR UPDATE
USING (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM')
WITH CHECK (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM');

ALTER TABLE ledger_entries ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS ledger_entries_select_all ON ledger_entries;
CREATE POLICY ledger_entries_select_all ON ledger_entries
FOR SELECT
USING (true);

-- Runtime roles may only insert ledger entries strictly tied to an existing same-merchant posted payment.
DROP POLICY IF EXISTS ledger_entries_insert_from_payment ON ledger_entries;
CREATE POLICY ledger_entries_insert_from_payment ON ledger_entries
FOR INSERT
WITH CHECK (
    EXISTS (
        SELECT 1
        FROM payments p
        WHERE p.id = ledger_entries.transaction_id
          AND p.amount_cents = ledger_entries.amount_cents
          AND p.currency = ledger_entries.currency
          AND (
              (ledger_entries.direction = 'DEBIT' AND p.source_account_id = ledger_entries.account_id)
              OR
              (ledger_entries.direction = 'CREDIT' AND p.destination_account_id = ledger_entries.account_id)
          )
    )
);
