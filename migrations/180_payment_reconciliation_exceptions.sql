-- Migration 180: Payment Reconciliation Exceptions & Cross-Table Composite Integrity
--
-- Purpose:
--   Durably record late-arriving succeeded gateway refunds that overlap an already-committed
--   financial correction (refund_after_correction), enforcing cross-record same-property
--   foreign key integrity and strict Migration 145 / Gate 2.1 RLS isolation.
--
-- Per-Role Permission Matrix (payment_reconciliation_exceptions):
--   +--------------------+-------------------------+---------------------------+---------------------------------------------------------+
--   | Role               | Table Privileges        | RLS Policy                | Effective Access                                        |
--   +--------------------+-------------------------+---------------------------+---------------------------------------------------------+
--   | PUBLIC             | None (REVOKED)          | N/A                       | Denied                                                  |
--   | pgapp_app          | None (REVOKED)          | None granted              | Denied (zero access; no app.is_platform_ops GUC bypass) |
--   | pgapp_platform_ops | SELECT, UPDATE          | USING (true) WITH CHECK   | Read & resolve exceptions via WithinPlatformOpsTx       |
--   | pgapp_worker       | SELECT, INSERT, UPDATE  | USING (true) WITH CHECK   | Webhook ReconcileRefundTransition & sweep inserts       |
--   | pgapp_maint        | SELECT, INSERT, UPDATE  | USING (true) WITH CHECK   | Maintenance, background sweep & migrations              |
--   +--------------------+-------------------------+---------------------------+---------------------------------------------------------+
--   DELETE is revoked from all application/ops/worker/maint roles to preserve audit durability.

SET lock_timeout = '5s';

-- 1. Idempotent composite unique constraints on parent tables to anchor same-property FKs
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'payments'::regclass
          AND conname = 'uq_payments_id_property'
    ) THEN
        ALTER TABLE payments
            ADD CONSTRAINT uq_payments_id_property UNIQUE (id, property_id);
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'gateway_refunds'::regclass
          AND conname = 'uq_gateway_refunds_id_payment_property'
    ) THEN
        ALTER TABLE gateway_refunds
            ADD CONSTRAINT uq_gateway_refunds_id_payment_property UNIQUE (id, payment_id, property_id);
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'financial_corrections'::regclass
          AND conname = 'uq_financial_corrections_id_property'
    ) THEN
        ALTER TABLE financial_corrections
            ADD CONSTRAINT uq_financial_corrections_id_property UNIQUE (id, property_id);
    END IF;
END $$;

-- 2. Partial lookup indexes on financial_corrections for 3-column participation checks
CREATE INDEX IF NOT EXISTS idx_financial_corrections_reversal
    ON financial_corrections (reversal_payment_id)
    WHERE reversal_payment_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_financial_corrections_corrected
    ON financial_corrections (corrected_payment_id)
    WHERE corrected_payment_id IS NOT NULL;

-- 3. Durable payment reconciliation exceptions table
CREATE TABLE IF NOT EXISTS payment_reconciliation_exceptions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    property_id     UUID NOT NULL REFERENCES properties(id) ON DELETE RESTRICT,
    payment_id      UUID NOT NULL,
    refund_id       UUID NOT NULL,
    correction_id   UUID NOT NULL,
    exception_type  TEXT NOT NULL CHECK (exception_type IN ('refund_after_correction')),
    amount_paise    BIGINT NOT NULL CHECK (amount_paise > 0),
    status          TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'investigating', 'resolved')),
    resolved_by     UUID REFERENCES users(id) ON DELETE RESTRICT,
    resolved_at     TIMESTAMPTZ,
    resolution_note TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT fk_pay_recon_exc_payment_prop
        FOREIGN KEY (payment_id, property_id)
        REFERENCES payments(id, property_id) ON DELETE RESTRICT,
    CONSTRAINT fk_pay_recon_exc_refund_pay_prop
        FOREIGN KEY (refund_id, payment_id, property_id)
        REFERENCES gateway_refunds(id, payment_id, property_id) ON DELETE RESTRICT,
    CONSTRAINT fk_pay_recon_exc_correction_prop
        FOREIGN KEY (correction_id, property_id)
        REFERENCES financial_corrections(id, property_id) ON DELETE RESTRICT,
    CONSTRAINT uq_pay_recon_exception_refund_type
        UNIQUE (refund_id, exception_type),
    CONSTRAINT chk_pay_recon_exception_resolution CHECK (
        (status IN ('open', 'investigating') AND resolved_by IS NULL AND resolved_at IS NULL)
        OR
        (status = 'resolved' AND resolved_by IS NOT NULL AND resolved_at IS NOT NULL
         AND resolution_note IS NOT NULL AND length(btrim(resolution_note)) >= 5)
    )
);

CREATE INDEX IF NOT EXISTS idx_pay_recon_exc_payment_status
    ON payment_reconciliation_exceptions (payment_id, status);

CREATE INDEX IF NOT EXISTS idx_pay_recon_exc_property_status
    ON payment_reconciliation_exceptions (property_id, status, created_at DESC);

-- 4. Database-enforced cross-record link trigger: payment_id must belong to correction_id in same property
CREATE OR REPLACE FUNCTION trg_validate_pay_recon_exc_correction_link()
RETURNS TRIGGER AS $$
DECLARE
    v_matched BOOLEAN;
BEGIN
    SELECT EXISTS (
        SELECT 1
        FROM financial_corrections fc
        WHERE fc.id = NEW.correction_id
          AND fc.property_id = NEW.property_id
          AND NEW.payment_id IN (fc.original_payment_id, fc.reversal_payment_id, fc.corrected_payment_id)
    ) INTO v_matched;

    IF NOT COALESCE(v_matched, FALSE) THEN
        RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: payment % is not linked to correction % in property %',
            NEW.payment_id, NEW.correction_id, NEW.property_id
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_validate_pay_recon_exc_correction_link ON payment_reconciliation_exceptions;
CREATE TRIGGER trg_validate_pay_recon_exc_correction_link
    BEFORE INSERT OR UPDATE ON payment_reconciliation_exceptions
    FOR EACH ROW
    EXECUTE FUNCTION trg_validate_pay_recon_exc_correction_link();

-- 5. Enable & FORCE RLS + least-privilege grants (Migration 145 / Gate 2.1 isolation; zero pgapp_app access)
ALTER TABLE payment_reconciliation_exceptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE payment_reconciliation_exceptions FORCE ROW LEVEL SECURITY;

REVOKE ALL ON payment_reconciliation_exceptions FROM PUBLIC, pgapp_app, pgapp_maint, pgapp_worker, pgapp_platform_ops;
GRANT SELECT, UPDATE ON payment_reconciliation_exceptions TO pgapp_platform_ops;
GRANT SELECT, INSERT, UPDATE ON payment_reconciliation_exceptions TO pgapp_maint, pgapp_worker;

DROP POLICY IF EXISTS payment_reconciliation_exceptions_platform_ops ON payment_reconciliation_exceptions;
CREATE POLICY payment_reconciliation_exceptions_platform_ops ON payment_reconciliation_exceptions
    FOR ALL TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);

DROP POLICY IF EXISTS payment_reconciliation_exceptions_maint ON payment_reconciliation_exceptions;
CREATE POLICY payment_reconciliation_exceptions_maint ON payment_reconciliation_exceptions
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);
