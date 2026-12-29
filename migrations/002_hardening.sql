-- Migration 002: Deferred Double-Entry Trigger (SQLSTATE P0002), Row-Level Security (RLS)
-- and upgrade safety constraints for any pre-existing v1 schema.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_id_currency_uniq') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_id_currency_uniq UNIQUE (id, currency);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_id_merchant_uniq') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_id_merchant_uniq UNIQUE (id, merchant_id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_system_reserved') THEN
        ALTER TABLE accounts ADD CONSTRAINT accounts_system_reserved CHECK (
            (account_type = 'SYSTEM_TREASURY' AND merchant_id = 'SYSTEM') OR
            (account_type <> 'SYSTEM_TREASURY' AND merchant_id <> 'SYSTEM')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ledger_entries_account_currency_fk') THEN
        ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_account_currency_fk
            FOREIGN KEY (account_id, currency) REFERENCES accounts (id, currency);
    END IF;
END
$$;

-- Deferred constraint trigger enforcing per-(transaction_id, currency) balance on INSERT, UPDATE, and DELETE.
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

-- Row-Level Security (RLS) applies to non-owner runtime roles (aegispay_app); table owner (aegispay_admin) bypasses for migrations/seeding.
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
