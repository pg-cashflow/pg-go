-- 145_platform_ops_role_and_rls_isolation.sql
--
-- Gate 2.1 Database Isolation Architecture:
--   1. Create dedicated least-privilege role `pgapp_platform_ops`
--      (NOSUPERUSER, NOCREATEDB, NOCREATEROLE, NOINHERIT, NOREPLICATION, NOBYPASSRLS, NOLOGIN).
--   2. Remove `app.is_platform_ops` GUC bypass from all RLS policies on
--      pgapp_app; pgapp_app is now strictly property-scoped everywhere.
--   3. Enable and FORCE RLS on `payout_reconciliation_case_events` and
--      restrict access strictly to `pgapp_platform_ops` (revoking from
--      pgapp_app, pgapp_maint, pgapp_worker, PUBLIC).
--   4. Grant least-privilege table & sequence access and RLS policies to
--      `pgapp_platform_ops` for platform payout & refund operations.
--   5. Add `requeue_count >= 0` constraint on `payment_commands` and align
--      3-char reason constraints on `platform_payout_reconciliation_cases`.
--   6. Post-condition assertions fail closed if any invariant is violated.

SET LOCAL lock_timeout = '5s';

-- ── 1. Create isolated pgapp_platform_ops role ───────────────────────────────

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_platform_ops') THEN
        CREATE ROLE pgapp_platform_ops
            WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS NOLOGIN;
    ELSE
        ALTER ROLE pgapp_platform_ops
            WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS NOLOGIN;
    END IF;
END $$;

GRANT USAGE ON SCHEMA public TO pgapp_platform_ops;

-- ── 2. Remove app.is_platform_ops from payout_batches, payout_items, payout_payees ──

DROP POLICY IF EXISTS payout_batches_app ON payout_batches;
CREATE POLICY payout_batches_app ON payout_batches
    FOR ALL TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS payout_batches_platform_ops ON payout_batches;
CREATE POLICY payout_batches_platform_ops ON payout_batches
    FOR ALL TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);

GRANT SELECT, UPDATE ON payout_batches TO pgapp_platform_ops;

DROP POLICY IF EXISTS payout_items_app ON payout_items;
CREATE POLICY payout_items_app ON payout_items
    FOR ALL TO pgapp_app
    USING (
        EXISTS (
            SELECT 1 FROM payout_payees pp
            WHERE pp.id = payout_items.payee_id
              AND pp.property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM payout_payees pp
            WHERE pp.id = payout_items.payee_id
              AND pp.property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS payout_items_platform_ops ON payout_items;
CREATE POLICY payout_items_platform_ops ON payout_items
    FOR ALL TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);

GRANT SELECT, UPDATE ON payout_items TO pgapp_platform_ops;

DROP POLICY IF EXISTS payout_payees_platform_ops_select ON payout_payees;
CREATE POLICY payout_payees_platform_ops_select ON payout_payees
    FOR SELECT TO pgapp_platform_ops
    USING (true);

GRANT SELECT ON payout_payees TO pgapp_platform_ops;

-- ── 3. Isolate platform_payout_reconciliation_cases ──────────────────────────

DROP POLICY IF EXISTS platform_payout_reconciliation_cases_app ON platform_payout_reconciliation_cases;
REVOKE ALL ON platform_payout_reconciliation_cases FROM pgapp_app;

DROP POLICY IF EXISTS platform_payout_reconciliation_cases_platform_ops ON platform_payout_reconciliation_cases;
CREATE POLICY platform_payout_reconciliation_cases_platform_ops ON platform_payout_reconciliation_cases
    FOR ALL TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);

GRANT SELECT, INSERT, UPDATE ON platform_payout_reconciliation_cases TO pgapp_platform_ops;

-- ── 4. Enable & FORCE RLS on payout_reconciliation_case_events ───────────────

ALTER TABLE payout_reconciliation_case_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE payout_reconciliation_case_events FORCE ROW LEVEL SECURITY;

REVOKE ALL ON payout_reconciliation_case_events FROM PUBLIC, pgapp_app, pgapp_maint, pgapp_worker;
REVOKE ALL ON SEQUENCE payout_reconciliation_case_events_id_seq FROM PUBLIC, pgapp_app, pgapp_maint, pgapp_worker;

GRANT SELECT, INSERT ON payout_reconciliation_case_events TO pgapp_platform_ops;
GRANT USAGE, SELECT ON SEQUENCE payout_reconciliation_case_events_id_seq TO pgapp_platform_ops;

DROP POLICY IF EXISTS payout_case_events_platform_ops_select ON payout_reconciliation_case_events;
CREATE POLICY payout_case_events_platform_ops_select ON payout_reconciliation_case_events
    FOR SELECT TO pgapp_platform_ops
    USING (true);

DROP POLICY IF EXISTS payout_case_events_platform_ops_insert ON payout_reconciliation_case_events;
CREATE POLICY payout_case_events_platform_ops_insert ON payout_reconciliation_case_events
    FOR INSERT TO pgapp_platform_ops
    WITH CHECK (true);

-- ── 5. Remove app.is_platform_ops from payment_commands & platform_refund_recovery_audit ──

DROP POLICY IF EXISTS payment_commands_app_select ON payment_commands;
CREATE POLICY payment_commands_app_select ON payment_commands
    FOR SELECT TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS payment_commands_app_update ON payment_commands;
CREATE POLICY payment_commands_app_update ON payment_commands
    FOR UPDATE TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS payment_commands_platform_ops_select ON payment_commands;
CREATE POLICY payment_commands_platform_ops_select ON payment_commands
    FOR SELECT TO pgapp_platform_ops
    USING (command_type = 'cashfree_refund_dispatch');

DROP POLICY IF EXISTS payment_commands_platform_ops_update ON payment_commands;
CREATE POLICY payment_commands_platform_ops_update ON payment_commands
    FOR UPDATE TO pgapp_platform_ops
    USING (command_type = 'cashfree_refund_dispatch')
    WITH CHECK (command_type = 'cashfree_refund_dispatch');

GRANT SELECT, UPDATE ON payment_commands TO pgapp_platform_ops;

DROP POLICY IF EXISTS platform_refund_recovery_audit_app_select ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_app_select ON platform_refund_recovery_audit
    FOR SELECT TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS platform_refund_recovery_audit_app_insert ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_app_insert ON platform_refund_recovery_audit
    FOR INSERT TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS platform_refund_recovery_audit_platform_ops_select ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_platform_ops_select ON platform_refund_recovery_audit
    FOR SELECT TO pgapp_platform_ops
    USING (true);

DROP POLICY IF EXISTS platform_refund_recovery_audit_platform_ops_insert ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_platform_ops_insert ON platform_refund_recovery_audit
    FOR INSERT TO pgapp_platform_ops
    WITH CHECK (true);

GRANT SELECT, INSERT ON platform_refund_recovery_audit TO pgapp_platform_ops;
GRANT USAGE, SELECT ON SEQUENCE platform_refund_recovery_audit_id_seq TO pgapp_platform_ops;

-- ── 6. Supporting read/event grants needed by platform_ops repositories ───────

GRANT SELECT ON properties TO pgapp_platform_ops;
GRANT SELECT ON users TO pgapp_platform_ops;

GRANT SELECT ON gateway_refunds TO pgapp_platform_ops;
DROP POLICY IF EXISTS gateway_refunds_platform_ops_select ON gateway_refunds;
CREATE POLICY gateway_refunds_platform_ops_select ON gateway_refunds
    FOR SELECT TO pgapp_platform_ops
    USING (true);

GRANT SELECT, INSERT ON events TO pgapp_platform_ops;
GRANT USAGE, SELECT ON SEQUENCE events_id_seq TO pgapp_platform_ops;
DROP POLICY IF EXISTS events_platform_ops_select ON events;
CREATE POLICY events_platform_ops_select ON events
    FOR SELECT TO pgapp_platform_ops
    USING (true);
DROP POLICY IF EXISTS events_platform_ops_insert ON events;
CREATE POLICY events_platform_ops_insert ON events
    FOR INSERT TO pgapp_platform_ops
    WITH CHECK (true);

-- ── 7. Constraints: non-negative requeue_count & 3-char reason parity ────────

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'payment_commands'::regclass
          AND conname = 'chk_payment_commands_requeue_count_nonnegative'
    ) THEN
        ALTER TABLE payment_commands
            ADD CONSTRAINT chk_payment_commands_requeue_count_nonnegative
            CHECK (requeue_count >= 0);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'platform_payout_reconciliation_cases'::regclass
          AND conname = 'chk_reconciliation_case_failure_reason_len'
    ) THEN
        ALTER TABLE platform_payout_reconciliation_cases
            ADD CONSTRAINT chk_reconciliation_case_failure_reason_len
            CHECK (failure_reason IS NULL OR char_length(trim(failure_reason)) >= 3);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'platform_payout_reconciliation_cases'::regclass
          AND conname = 'chk_reconciliation_case_rejection_reason_len'
    ) THEN
        ALTER TABLE platform_payout_reconciliation_cases
            ADD CONSTRAINT chk_reconciliation_case_rejection_reason_len
            CHECK (rejection_reason IS NULL OR char_length(trim(rejection_reason)) >= 3);
    END IF;
END $$;

-- ── 8. Post-condition verification (fail closed on any isolation gap) ─────────

DO $$
DECLARE
    is_super      BOOLEAN;
    is_bypass     BOOLEAN;
    is_inherit    BOOLEAN;
    rls_enabled   BOOLEAN;
    rls_forced    BOOLEAN;
    guc_pol_count INT;
    cross_member  INT;
BEGIN
    SELECT rolsuper, rolbypassrls, rolinherit
    INTO is_super, is_bypass, is_inherit
    FROM pg_roles
    WHERE rolname = 'pgapp_platform_ops';

    IF is_super IS DISTINCT FROM FALSE OR is_bypass IS DISTINCT FROM FALSE OR is_inherit IS DISTINCT FROM FALSE THEN
        RAISE EXCEPTION 'migration 145 failed: pgapp_platform_ops attributes invalid (super=%, bypass=%, inherit=%)',
            is_super, is_bypass, is_inherit;
    END IF;

    SELECT COUNT(*) INTO cross_member
    FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid
    JOIN pg_roles g ON g.oid = m.member
    WHERE (r.rolname = 'pgapp_platform_ops' AND g.rolname IN ('pgapp_app', 'pgapp_maint', 'pgapp_worker'))
       OR (g.rolname = 'pgapp_platform_ops' AND r.rolname IN ('pgapp_app', 'pgapp_maint', 'pgapp_worker'));

    IF cross_member > 0 THEN
        RAISE EXCEPTION 'migration 145 failed: unexpected role membership between pgapp_platform_ops and app/maint/worker';
    END IF;

    SELECT relrowsecurity, relforcerowsecurity
    INTO rls_enabled, rls_forced
    FROM pg_class
    WHERE oid = 'public.payout_reconciliation_case_events'::regclass;

    IF rls_enabled IS DISTINCT FROM TRUE OR rls_forced IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 145 failed: payout_reconciliation_case_events RLS enabled=%, forced=%',
            rls_enabled, rls_forced;
    END IF;

    IF has_table_privilege('pgapp_app', 'public.payout_reconciliation_case_events', 'SELECT')
       OR has_table_privilege('pgapp_maint', 'public.payout_reconciliation_case_events', 'SELECT')
       OR has_table_privilege('pgapp_worker', 'public.payout_reconciliation_case_events', 'SELECT') THEN
        RAISE EXCEPTION 'migration 145 failed: non-platform role retains SELECT on payout_reconciliation_case_events';
    END IF;

    IF NOT has_table_privilege('pgapp_platform_ops', 'public.payout_reconciliation_case_events', 'SELECT')
       OR NOT has_table_privilege('pgapp_platform_ops', 'public.payout_reconciliation_case_events', 'INSERT')
       OR has_table_privilege('pgapp_platform_ops', 'public.payout_reconciliation_case_events', 'UPDATE')
       OR has_table_privilege('pgapp_platform_ops', 'public.payout_reconciliation_case_events', 'DELETE') THEN
        RAISE EXCEPTION 'migration 145 failed: pgapp_platform_ops privileges invalid on payout_reconciliation_case_events';
    END IF;

    SELECT COUNT(*) INTO guc_pol_count
    FROM pg_policies
    WHERE schemaname = 'public'
      AND (coalesce(qual, '') ILIKE '%is_platform_ops%' OR coalesce(with_check, '') ILIKE '%is_platform_ops%');

    IF guc_pol_count > 0 THEN
        RAISE EXCEPTION 'migration 145 failed: % RLS policy(ies) still reference is_platform_ops', guc_pol_count;
    END IF;
END $$;
