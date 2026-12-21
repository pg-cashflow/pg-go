-- Run only through TEST_MAINT_DATABASE_URL after the PowerShell identity check.
-- Expected runtime identity: session_user = current_user = pgapp_maint.

\set ON_ERROR_STOP on

DO $$
BEGIN
    IF session_user <> 'pgapp_maint' OR current_user <> 'pgapp_maint' THEN
        RAISE EXCEPTION 'wrong role: session_user=%, current_user=%', session_user, current_user;
    END IF;
    RAISE NOTICE 'PASS: session_user=current_user=pgapp_maint';
END
$$;

-- Verify that both row-level security switches are enabled and forced.
SELECT relname, relrowsecurity, relforcerowsecurity
FROM pg_class
WHERE oid = 'public.platform_payout_batch_approval_cases'::regclass;

DO $$
DECLARE
    rls_enabled BOOLEAN;
    rls_forced BOOLEAN;
BEGIN
    SELECT relrowsecurity, relforcerowsecurity
      INTO rls_enabled, rls_forced
      FROM pg_class
     WHERE oid = 'public.platform_payout_batch_approval_cases'::regclass;
    IF NOT COALESCE(rls_enabled, FALSE) OR NOT COALESCE(rls_forced, FALSE) THEN
        RAISE EXCEPTION 'FAIL: platform_payout_batch_approval_cases must ENABLE and FORCE RLS';
    END IF;
    RAISE NOTICE 'PASS: RLS is enabled and forced';
END
$$;

SELECT policyname, roles, cmd, qual, with_check
FROM pg_policies
WHERE schemaname = 'public'
  AND tablename = 'platform_payout_batch_approval_cases'
ORDER BY policyname;

-- Effective privileges include inherited grants and role memberships.
SELECT
    pg_get_userbyid(c.relowner) AS table_owner,
    r.rolname,
    r.rolsuper,
    r.rolbypassrls,
    has_table_privilege(r.rolname, c.oid, 'SELECT') AS can_select,
    has_table_privilege(r.rolname, c.oid, 'INSERT') AS can_insert,
    has_table_privilege(r.rolname, c.oid, 'UPDATE') AS can_update,
    has_table_privilege(r.rolname, c.oid, 'DELETE') AS can_delete
FROM pg_class c
CROSS JOIN pg_roles r
WHERE c.oid = 'public.platform_payout_batch_approval_cases'::regclass
  AND r.rolname IN (
      'pgapp_maint',
      'pgapp_app',
      'pgapp_worker',
      'pgapp_platform_ops'
  )
ORDER BY r.rolname;

-- Inspect role inheritance and memberships for pgapp_maint.
SELECT
    m.rolname AS member_role,
    g.rolname AS granted_role,
    am.admin_option,
    am.inherit_option,
    am.set_option
FROM pg_auth_members am
JOIN pg_roles m ON m.oid = am.member
JOIN pg_roles g ON g.oid = am.roleid
WHERE m.rolname IN ('pgapp_maint', 'pgapp_app', 'pgapp_worker', 'pgapp_platform_ops')
ORDER BY m.rolname, g.rolname;

-- Assert exact least-privilege expectations for pgapp_maint using SET LOCAL ROLE pgapp_maint.
BEGIN;
SET LOCAL ROLE pgapp_maint;

DO $$
DECLARE
    tbl OID := 'public.platform_payout_batch_approval_cases'::regclass;
    can_sel BOOLEAN := has_table_privilege('pgapp_maint', tbl, 'SELECT');
    can_ins BOOLEAN := has_table_privilege('pgapp_maint', tbl, 'INSERT');
    can_upd BOOLEAN := has_table_privilege('pgapp_maint', tbl, 'UPDATE');
    can_del BOOLEAN := has_table_privilege('pgapp_maint', tbl, 'DELETE');
BEGIN
    IF NOT can_sel THEN
        RAISE EXCEPTION 'FAIL: pgapp_maint must have SELECT on platform_payout_batch_approval_cases';
    END IF;
    IF can_ins OR can_upd OR can_del THEN
        RAISE EXCEPTION 'FAIL: pgapp_maint has unexpected write privileges (INSERT=%, UPDATE=%, DELETE=%)', can_ins, can_upd, can_del;
    END IF;
    RAISE NOTICE 'PASS: pgapp_maint privileges match least-privilege contract (SELECT=true, INSERT=false, UPDATE=false, DELETE=false)';
END
$$;

-- Runtime SELECT probe must succeed (0 rows is valid).
SELECT COUNT(*) AS maint_visible_approval_cases FROM public.platform_payout_batch_approval_cases;

-- Runtime INSERT/UPDATE/DELETE probes must fail with insufficient_privilege (42501).
DO $$
BEGIN
    BEGIN
        INSERT INTO public.platform_payout_batch_approval_cases (
            payout_batch_id, property_id, maker_id, batch_snapshot, snapshot_hash, notes, evidence_ref, evidence_hash
        ) VALUES (
            gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 'probe', 'probe', 'probe', 'probe'
        );
        RAISE EXCEPTION 'FAIL: pgapp_maint INSERT unexpectedly succeeded';
    EXCEPTION WHEN insufficient_privilege THEN
        RAISE NOTICE 'PASS: pgapp_maint INSERT denied (42501)';
    END;

    BEGIN
        UPDATE public.platform_payout_batch_approval_cases SET notes = 'probe' WHERE FALSE;
        RAISE EXCEPTION 'FAIL: pgapp_maint UPDATE unexpectedly succeeded';
    EXCEPTION WHEN insufficient_privilege THEN
        RAISE NOTICE 'PASS: pgapp_maint UPDATE denied (42501)';
    END;

    BEGIN
        DELETE FROM public.platform_payout_batch_approval_cases WHERE FALSE;
        RAISE EXCEPTION 'FAIL: pgapp_maint DELETE unexpectedly succeeded';
    EXCEPTION WHEN insufficient_privilege THEN
        RAISE NOTICE 'PASS: pgapp_maint DELETE denied (42501)';
    END;
END
$$;

ROLLBACK;
