-- Migration 196: Create bulk_mark_paid_batches with FORCE ROW LEVEL SECURITY,
-- composite property-scoped idempotency/batch invariants, B1 lifecycle trigger,
-- and payments.batch_ref linkage (B2 NULL-property guard + composite FK NOT VALID).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS public.bulk_mark_paid_batches (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_ref               TEXT NOT NULL,
    property_id             UUID NOT NULL REFERENCES public.properties(id),
    actor_user_id           UUID NOT NULL REFERENCES public.users(id),
    status                  TEXT NOT NULL CHECK (status IN ('previewed', 'confirmed', 'expired', 'conflicted')),
    due_ids                 UUID[] NOT NULL CHECK (CARDINALITY(due_ids) BETWEEN 1 AND 50),
    snapshot_items          JSONB NOT NULL,
    payload_hash            TEXT NOT NULL,
    expected_total_paise    BIGINT NOT NULL CHECK (expected_total_paise > 0),
    idempotency_key         TEXT,
    request_fingerprint     TEXT,
    settled_count           INT,
    total_settled_paise     BIGINT,
    committed_response_json JSONB,
    expires_at              TIMESTAMPTZ NOT NULL,
    confirmed_at            TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_bulk_mark_paid_batches_batch_ref
        UNIQUE (batch_ref),
    CONSTRAINT uq_bulk_mark_paid_batches_property_batch_ref
        UNIQUE (property_id, batch_ref),
    CONSTRAINT uq_bulk_mark_paid_idempotency
        UNIQUE (property_id, actor_user_id, idempotency_key),
    CONSTRAINT chk_bulk_mark_paid_confirmed_fields CHECK (
        (
            status = 'confirmed'
            AND idempotency_key IS NOT NULL
            AND request_fingerprint IS NOT NULL
            AND settled_count IS NOT NULL
            AND total_settled_paise IS NOT NULL
            AND committed_response_json IS NOT NULL
            AND confirmed_at IS NOT NULL
        )
        OR (
            status IN ('previewed', 'expired', 'conflicted')
            AND idempotency_key IS NULL
            AND request_fingerprint IS NULL
            AND settled_count IS NULL
            AND total_settled_paise IS NULL
            AND committed_response_json IS NULL
            AND confirmed_at IS NULL
        )
    )
);

CREATE INDEX IF NOT EXISTS idx_bulk_mark_paid_batches_prop_status_exp
    ON public.bulk_mark_paid_batches (property_id, status, expires_at);

CREATE INDEX IF NOT EXISTS idx_bulk_mark_paid_batches_actor_user_id
    ON public.bulk_mark_paid_batches (actor_user_id);

-- Counter inherited ALTER DEFAULT PRIVILEGES (migrations 057/058/069) before applying least-privilege grants.
REVOKE ALL PRIVILEGES ON TABLE public.bulk_mark_paid_batches
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;

GRANT SELECT, INSERT, UPDATE ON TABLE public.bulk_mark_paid_batches TO pgapp_app;
GRANT SELECT, UPDATE, DELETE ON TABLE public.bulk_mark_paid_batches TO pgapp_maint;

-- pgapp_worker and pgapp_platform_ops intentionally receive ZERO grants and ZERO policies.
ALTER TABLE public.bulk_mark_paid_batches ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bulk_mark_paid_batches FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS bulk_mark_paid_batches_app_select ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_app_insert ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_app_update ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_select ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_update ON public.bulk_mark_paid_batches;
DROP POLICY IF EXISTS bulk_mark_paid_batches_maint_delete ON public.bulk_mark_paid_batches;

-- pgapp_app: strictly property-scoped; unset app.current_property_id fails closed to NULL / 0 rows.
CREATE POLICY bulk_mark_paid_batches_app_select ON public.bulk_mark_paid_batches
    FOR SELECT
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_app_insert ON public.bulk_mark_paid_batches
    FOR INSERT
    TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_app_update ON public.bulk_mark_paid_batches
    FOR UPDATE
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

-- pgapp_maint: PG18 NULLIF guard; allowing unset app.current_property_id IS NULL is INTENTIONAL for
-- global cross-property runDaily maintenance cleanup and strictly restricted to pgapp_maint.
-- Maintenance DELETE is strictly restricted to status = 'expired' AND expires_at <= statement_timestamp() - INTERVAL '90 days'
-- (90-day operational retention proposal; active 'previewed', premature 'expired', 'confirmed',
-- and 'conflicted' audit rows cannot be deleted even by pgapp_maint).
CREATE POLICY bulk_mark_paid_batches_maint_select ON public.bulk_mark_paid_batches
    FOR SELECT
    TO pgapp_maint
    USING (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY bulk_mark_paid_batches_maint_update ON public.bulk_mark_paid_batches
    FOR UPDATE
    TO pgapp_maint
    USING (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'previewed'
    )
    WITH CHECK (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'expired'
    );

CREATE POLICY bulk_mark_paid_batches_maint_delete ON public.bulk_mark_paid_batches
    FOR DELETE
    TO pgapp_maint
    USING (
        (
            NULLIF(current_setting('app.current_property_id', true), '') IS NULL
            OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
        AND status = 'expired'
        AND expires_at <= statement_timestamp() - INTERVAL '90 days'
    );

-- B1 State-Transition, Expiry & Immutability Guard across ALL roles.
CREATE OR REPLACE FUNCTION public.enforce_bulk_mark_paid_batches_lifecycle()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'previewed' THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches INSERT must start in previewed status (got %)', NEW.status
                USING ERRCODE = 'check_violation';
        END IF;
        IF NEW.idempotency_key IS NOT NULL
            OR NEW.request_fingerprint IS NOT NULL
            OR NEW.settled_count IS NOT NULL
            OR NEW.total_settled_paise IS NOT NULL
            OR NEW.committed_response_json IS NOT NULL
            OR NEW.confirmed_at IS NOT NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches INSERT must not pre-populate confirmation fields'
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        IF OLD.status <> 'expired'
            OR OLD.expires_at > statement_timestamp() - INTERVAL '90 days' THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches row % in status % (expires_at %) cannot be deleted before 90-day expired retention window', OLD.batch_ref, OLD.status, OLD.expires_at
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN OLD;
    END IF;

    -- TG_OP = 'UPDATE'
    IF OLD.status <> 'previewed' THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches row % in terminal status % is immutable', OLD.batch_ref, OLD.status
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.status NOT IN ('confirmed', 'expired', 'conflicted') THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches invalid transition from previewed to %', NEW.status
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.batch_ref IS DISTINCT FROM OLD.batch_ref
        OR NEW.property_id IS DISTINCT FROM OLD.property_id
        OR NEW.actor_user_id IS DISTINCT FROM OLD.actor_user_id
        OR NEW.due_ids IS DISTINCT FROM OLD.due_ids
        OR NEW.snapshot_items IS DISTINCT FROM OLD.snapshot_items
        OR NEW.payload_hash IS DISTINCT FROM OLD.payload_hash
        OR NEW.expected_total_paise IS DISTINCT FROM OLD.expected_total_paise
        OR NEW.expires_at IS DISTINCT FROM OLD.expires_at
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'bulk_mark_paid_batches snapshot columns are immutable on UPDATE for %', OLD.batch_ref
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.status = 'confirmed' AND clock_timestamp() >= OLD.expires_at THEN
        RAISE EXCEPTION 'bulk_mark_paid preview expired'
            USING ERRCODE = 'check_violation',
                  CONSTRAINT = 'chk_bulk_mark_paid_preview_not_expired';
    END IF;

    IF NEW.status = 'confirmed' THEN
        IF NEW.idempotency_key IS NULL
            OR NEW.request_fingerprint IS NULL
            OR NEW.settled_count IS NULL
            OR NEW.total_settled_paise IS NULL
            OR NEW.committed_response_json IS NULL
            OR NEW.confirmed_at IS NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches confirmed transition requires all confirmation fields for %', OLD.batch_ref
                USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        -- NEW.status IN ('expired', 'conflicted')
        IF NEW.idempotency_key IS NOT NULL
            OR NEW.request_fingerprint IS NOT NULL
            OR NEW.settled_count IS NOT NULL
            OR NEW.total_settled_paise IS NOT NULL
            OR NEW.committed_response_json IS NOT NULL
            OR NEW.confirmed_at IS NOT NULL THEN
            RAISE EXCEPTION 'bulk_mark_paid_batches status % requires NULL confirmation fields for %', NEW.status, OLD.batch_ref
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_bulk_mark_paid_batches_immutable ON public.bulk_mark_paid_batches;
DROP TRIGGER IF EXISTS trg_bulk_mark_paid_batches_lifecycle ON public.bulk_mark_paid_batches;
CREATE TRIGGER trg_bulk_mark_paid_batches_lifecycle
    BEFORE INSERT OR UPDATE OR DELETE ON public.bulk_mark_paid_batches
    FOR EACH ROW
    EXECUTE FUNCTION public.enforce_bulk_mark_paid_batches_lifecycle();

-- Additive nullable linkage on payments + unconditional NULL-property guard (B2) + composite FK (NOT VALID in 196;
-- validated separately in Migration 198 under SHARE UPDATE EXCLUSIVE after 196 commits).
ALTER TABLE public.payments
    ADD COLUMN IF NOT EXISTS batch_ref TEXT;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'public.payments'::regclass
          AND conname = 'chk_payment_batch_requires_property'
    ) THEN
        ALTER TABLE public.payments
            ADD CONSTRAINT chk_payment_batch_requires_property
            CHECK (
                batch_ref IS NULL
                OR property_id IS NOT NULL
            )
            NOT VALID;
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'public.payments'::regclass
          AND conname = 'fk_payments_bulk_batch'
    ) THEN
        ALTER TABLE public.payments
            ADD CONSTRAINT fk_payments_bulk_batch
            FOREIGN KEY (property_id, batch_ref)
            REFERENCES public.bulk_mark_paid_batches (property_id, batch_ref)
            ON DELETE RESTRICT
            NOT VALID;
    END IF;
END;
$$;
