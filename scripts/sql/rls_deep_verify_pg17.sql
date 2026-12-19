-- AUTH-01 Deep PostgreSQL 17 RLS Verification Script
--
-- Verifies:
--   1. pgapp_app and pgapp_maint have NOBYPASSRLS.
--   2. Every property-scoped table has ENABLE + FORCE ROW LEVEL SECURITY.
--   3. Every pgapp_app policy on property-scoped tables is non-permissive (not USING (true))
--      and enforces WITH CHECK on write policies.
--   4. Live 2-property and 2-tenant cross-scope isolation under SET LOCAL ROLE pgapp_app.
--
-- Run:
--   psql "$TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -f scripts/sql/rls_deep_verify_pg17.sql
--
-- Safe on test databases: wrapped in a transaction that ends in ROLLBACK.

\set ON_ERROR_STOP on
BEGIN;

-- 1. Role bypass check
DO $$
DECLARE
    app_bypass boolean;
    maint_bypass boolean;
BEGIN
    SELECT rolbypassrls INTO app_bypass FROM pg_roles WHERE rolname = 'pgapp_app';
    IF app_bypass IS DISTINCT FROM false THEN
        RAISE EXCEPTION 'FAIL: pgapp_app must exist and have NOBYPASSRLS (got %)', app_bypass;
    END IF;

    SELECT rolbypassrls INTO maint_bypass FROM pg_roles WHERE rolname = 'pgapp_maint';
    IF maint_bypass IS DISTINCT FROM false THEN
        RAISE EXCEPTION 'FAIL: pgapp_maint must exist and have NOBYPASSRLS (got %)', maint_bypass;
    END IF;
END $$;

-- 2. Verify all property_id tables have FORCE RLS and non-trivial pgapp_app policies
DO $$
DECLARE
    r record;
    bad_tables text[] := ARRAY[]::text[];
    permissive_app text[] := ARRAY[]::text[];
    missing_with_check text[] := ARRAY[]::text[];
BEGIN
    FOR r IN
        SELECT c.oid, c.relname, c.relrowsecurity, c.relforcerowsecurity
        FROM pg_class c
        WHERE c.relnamespace = 'public'::regnamespace
          AND c.relkind = 'r'
          AND EXISTS (
              SELECT 1 FROM information_schema.columns ic
              WHERE ic.table_schema = 'public'
                AND ic.table_name = c.relname
                AND ic.column_name = 'property_id'
          )
    LOOP
        IF NOT (r.relrowsecurity AND r.relforcerowsecurity) THEN
            bad_tables := bad_tables || r.relname;
        END IF;

        -- Check pgapp_app policies are not USING (true)
        IF EXISTS (
            SELECT 1
            FROM pg_policies p
            WHERE p.schemaname = 'public'
              AND p.tablename = r.relname
              AND 'pgapp_app' = ANY(p.roles)
              AND btrim(coalesce(p.qual, '')) IN ('true', '(true)')
        ) THEN
            permissive_app := permissive_app || r.relname;
        END IF;

        -- Check pgapp_app ALL/INSERT/UPDATE policies have WITH CHECK
        IF EXISTS (
            SELECT 1
            FROM pg_policies p
            WHERE p.schemaname = 'public'
              AND p.tablename = r.relname
              AND 'pgapp_app' = ANY(p.roles)
              AND p.cmd IN ('ALL', 'INSERT', 'UPDATE')
              AND btrim(coalesce(p.with_check, '')) = ''
        ) THEN
            missing_with_check := missing_with_check || r.relname;
        END IF;
    END LOOP;

    IF array_length(bad_tables, 1) IS NOT NULL THEN
        RAISE EXCEPTION 'FAIL: property-scoped tables missing ENABLE+FORCE RLS: %', bad_tables;
    END IF;
    IF array_length(permissive_app, 1) IS NOT NULL THEN
        RAISE EXCEPTION 'FAIL: pgapp_app has USING (true) policy on: %', permissive_app;
    END IF;
    IF array_length(missing_with_check, 1) IS NOT NULL THEN
        RAISE EXCEPTION 'FAIL: pgapp_app write policy missing WITH CHECK on: %', missing_with_check;
    END IF;
END $$;

-- 3. Live 2-property & 2-tenant isolation smoke test under pgapp_app
DO $$
DECLARE
    prop_a uuid := gen_random_uuid();
    prop_b uuid := gen_random_uuid();
    tenant_a uuid := gen_random_uuid();
    tenant_b uuid := gen_random_uuid();
    due_a uuid := gen_random_uuid();
    due_b uuid := gen_random_uuid();
    cnt int;
BEGIN
    INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code) VALUES
        (prop_a, 'RLS Verify Prop A', '1 A Rd', '+919999000001', 'rls-a@upi', 'Owner A', 'rlsa@test.local', 'VA' || substr(prop_a::text, 1, 6)),
        (prop_b, 'RLS Verify Prop B', '2 B Rd', '+919999000002', 'rls-b@upi', 'Owner B', 'rlsb@test.local', 'VB' || substr(prop_b::text, 1, 6));

    INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status) VALUES
        (tenant_a, prop_a, 'Tenant A', '+919999000011', 500000, 5, 'active'),
        (tenant_b, prop_a, 'Tenant B', '+919999000012', 600000, 5, 'active');

    INSERT INTO dues (id, property_id, tenant_id, due_code, kind, status, amount, original_amount, period_start, period_end, due_date) VALUES
        (due_a, prop_a, tenant_a, 'D' || substr(due_a::text, 1, 7), 'rent', 'pending', 500000, 500000, CURRENT_DATE - 30, CURRENT_DATE, CURRENT_DATE),
        (due_b, prop_a, tenant_b, 'D' || substr(due_b::text, 1, 7), 'rent', 'pending', 600000, 600000, CURRENT_DATE - 30, CURRENT_DATE, CURRENT_DATE);

    SET LOCAL ROLE pgapp_app;

    -- Unscoped session must see 0 rows
    PERFORM set_config('app.current_property_id', '', true);
    PERFORM set_config('app.current_tenant_id', '', true);
    SELECT count(*) INTO cnt FROM dues WHERE id IN (due_a, due_b);
    IF cnt <> 0 THEN
        RAISE EXCEPTION 'FAIL: unscoped pgapp_app session saw % dues rows', cnt;
    END IF;

    -- Property B must not see Property A dues
    PERFORM set_config('app.current_property_id', prop_b::text, true);
    SELECT count(*) INTO cnt FROM dues WHERE id IN (due_a, due_b);
    IF cnt <> 0 THEN
        RAISE EXCEPTION 'FAIL: Property B saw % Property A dues rows', cnt;
    END IF;

    -- Tenant A under Property A must not see Tenant B dues
    PERFORM set_config('app.current_property_id', prop_a::text, true);
    PERFORM set_config('app.current_role', 'tenant', true);
    PERFORM set_config('app.current_tenant_id', tenant_a::text, true);
    SELECT count(*) INTO cnt FROM dues WHERE id = due_b;
    IF cnt <> 0 THEN
        RAISE EXCEPTION 'FAIL: Tenant A saw Tenant B due row';
    END IF;

    -- Cross-property INSERT must fail RLS WITH CHECK
    BEGIN
        INSERT INTO dues (id, property_id, tenant_id, due_code, kind, status, amount, original_amount, period_start, period_end, due_date)
        VALUES (gen_random_uuid(), prop_b, tenant_a, 'DX' || substr(gen_random_uuid()::text, 1, 6), 'rent', 'pending', 10000, 10000, CURRENT_DATE - 30, CURRENT_DATE, CURRENT_DATE);
        RAISE EXCEPTION 'FAIL: cross-property INSERT into dues succeeded under pgapp_app';
    EXCEPTION WHEN insufficient_privilege THEN
        NULL; -- expected
    END;

    RESET ROLE;
END $$;

ROLLBACK;
