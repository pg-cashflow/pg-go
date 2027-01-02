-- Migration 201: Harden RLS policies and least-privilege grants on
-- public.financial_journal_entries, peer append-only ledger tables, and public.outbox_events (SS-0007).
--
-- Scope & Design (smallest security blast radius):
--   1. Re-assert least-privilege effective table, column, and sequence ACLs on public.outbox_events,
--      public.outbox_events_id_seq, public.financial_journal_entries, and 4 peer append-only tables
--      (capital_transactions, expense_payments, payout_records, payout_record_items):
--        - Denied principals (zero table/column privileges incl. MAINTAIN & WITH GRANT OPTION;
--          zero sequence privileges incl. WITH GRANT OPTION):
--            PUBLIC, pgapp_platform_ops, pgapp_platform_ops_login,
--            pgapp_auth_writer (closes grant leaked by migrations/153:202),
--            pgapp_auth_lookup, pgapp_recon_trigger_validator
--        - public.outbox_events:
--            pgapp_app: SELECT, INSERT only (property-scoped); sequence USAGE only (no grant options)
--            pgapp_worker: SELECT, INSERT, UPDATE only (global; DELETE DENIED — worker never calls CleanupEvents);
--              sequence USAGE, SELECT, UPDATE only (no grant options)
--            pgapp_maint: SELECT, INSERT, UPDATE, DELETE only (global; CleanupEvents uses maintPool);
--              sequence USAGE, SELECT, UPDATE only (no grant options)
--        - public.financial_journal_entries & 4 peer append-only tables:
--            pgapp_app, pgapp_worker, pgapp_maint: SELECT, INSERT only (no UPDATE/DELETE/TRUNCATE/REFERENCES/TRIGGER/MAINTAIN or grant options)
--   2. Rewrite public.financial_journal_entries policies from FOR ALL to command-specific
--      FOR SELECT and FOR INSERT policies for pgapp_app and (pgapp_maint, pgapp_worker).
--   3. Replace public.outbox_events FOR ALL maintenance policy with 4 command-specific policies:
--        - outbox_events_maint_select: SELECT for pgapp_maint, pgapp_worker (global dispatcher discovery)
--        - outbox_events_maint_insert: INSERT for pgapp_maint, pgapp_worker (system/recon alert enqueue)
--        - outbox_events_maint_update: UPDATE for pgapp_maint, pgapp_worker (claim/dispatch/backoff)
--        - outbox_events_maint_delete: DELETE for pgapp_maint ONLY (CleanupEvents on maintPool)
--      while preserving property-scoped outbox_events_app_select and outbox_events_app_insert.
--   4. Preserve all 4 peer append-only tables' existing RLS policies WITHOUT rewriting them;
--      explicitly verify ENABLE/FORCE RLS, exact policy names, counts, roles (order-independent),
--      commands, and exact canonicalized USING/WITH CHECK expressions fail-closed.
--   5. Assert role safety attributes (NOLOGIN, NOSUPERUSER, NOBYPASSRLS), transitive pg_has_role()
--      USAGE/SET boundaries, dynamic table-owner (pg_class.relowner) & BYPASSRLS/SUPERUSER
--      non-escalation, admin_option boundaries, has_any_column_privilege() invariants,
--      PG17+ MAINTAIN privilege (tables only), and zero WITH GRANT OPTION.
--
-- Historical migrations 057, 058, 065, 069, 127, 128, 129, 131, 153 remain untouched to preserve
-- schema_migrations SHA-256 checksum immutability.

SET LOCAL lock_timeout = '5s';

-- ── 1. Ensure RLS is enabled and forced on target tables (idempotent) ────────

ALTER TABLE public.financial_journal_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.financial_journal_entries FORCE ROW LEVEL SECURITY;

ALTER TABLE public.outbox_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.outbox_events FORCE ROW LEVEL SECURITY;

-- ── 2. Least-privilege table & sequence ACLs ─────────────────────────────────

-- 2a. public.outbox_events & public.outbox_events_id_seq
REVOKE ALL PRIVILEGES ON TABLE public.outbox_events
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_maint,
         pgapp_platform_ops, pgapp_platform_ops_login,
         pgapp_auth_writer, pgapp_auth_lookup, pgapp_recon_trigger_validator;
REVOKE ALL PRIVILEGES ON SEQUENCE public.outbox_events_id_seq
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_maint,
         pgapp_platform_ops, pgapp_platform_ops_login,
         pgapp_auth_writer, pgapp_auth_lookup, pgapp_recon_trigger_validator;

GRANT SELECT, INSERT ON TABLE public.outbox_events TO pgapp_app;
GRANT USAGE ON SEQUENCE public.outbox_events_id_seq TO pgapp_app;

GRANT SELECT, INSERT, UPDATE ON TABLE public.outbox_events TO pgapp_worker;
GRANT USAGE, SELECT, UPDATE ON SEQUENCE public.outbox_events_id_seq TO pgapp_worker;

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.outbox_events TO pgapp_maint;
GRANT USAGE, SELECT, UPDATE ON SEQUENCE public.outbox_events_id_seq TO pgapp_maint;

-- 2b. public.financial_journal_entries (strictly append-only: SELECT, INSERT only)
REVOKE ALL PRIVILEGES ON TABLE public.financial_journal_entries
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_maint,
         pgapp_platform_ops, pgapp_platform_ops_login,
         pgapp_auth_writer, pgapp_auth_lookup, pgapp_recon_trigger_validator;

GRANT SELECT, INSERT ON TABLE public.financial_journal_entries
    TO pgapp_app, pgapp_worker, pgapp_maint;

-- 2c. Peer append-only ledger tables (defensive ACL re-assertion; policies preserved & verified below)
REVOKE ALL PRIVILEGES ON TABLE
    public.capital_transactions,
    public.expense_payments,
    public.payout_records,
    public.payout_record_items
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_maint,
         pgapp_platform_ops, pgapp_platform_ops_login,
         pgapp_auth_writer, pgapp_auth_lookup, pgapp_recon_trigger_validator;

GRANT SELECT, INSERT ON TABLE
    public.capital_transactions,
    public.expense_payments,
    public.payout_records,
    public.payout_record_items
    TO pgapp_app, pgapp_worker, pgapp_maint;

-- ── 3. Command-specific RLS policies on public.financial_journal_entries ─────

DROP POLICY IF EXISTS financial_journal_entries_app ON public.financial_journal_entries;
DROP POLICY IF EXISTS financial_journal_entries_app_select ON public.financial_journal_entries;
DROP POLICY IF EXISTS financial_journal_entries_app_insert ON public.financial_journal_entries;
DROP POLICY IF EXISTS financial_journal_entries_maint ON public.financial_journal_entries;
DROP POLICY IF EXISTS financial_journal_entries_maint_select ON public.financial_journal_entries;
DROP POLICY IF EXISTS financial_journal_entries_maint_insert ON public.financial_journal_entries;

CREATE POLICY financial_journal_entries_app_select ON public.financial_journal_entries
    FOR SELECT
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY financial_journal_entries_app_insert ON public.financial_journal_entries
    FOR INSERT
    TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY financial_journal_entries_maint_select ON public.financial_journal_entries
    FOR SELECT
    TO pgapp_maint, pgapp_worker
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY financial_journal_entries_maint_insert ON public.financial_journal_entries
    FOR INSERT
    TO pgapp_maint, pgapp_worker
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

-- ── 4. Command-specific RLS policies on public.outbox_events ─────────────────

DROP POLICY IF EXISTS outbox_events_app ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_app_select ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_app_insert ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_maint ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_maint_select ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_maint_insert ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_maint_update ON public.outbox_events;
DROP POLICY IF EXISTS outbox_events_maint_delete ON public.outbox_events;

CREATE POLICY outbox_events_app_select ON public.outbox_events
    FOR SELECT
    TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY outbox_events_app_insert ON public.outbox_events
    FOR INSERT
    TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

-- Trusted background/maintenance roles only (verified NOLOGIN, NOSUPERUSER, NOBYPASSRLS below).
CREATE POLICY outbox_events_maint_select ON public.outbox_events
    FOR SELECT
    TO pgapp_maint, pgapp_worker
    USING (true);

CREATE POLICY outbox_events_maint_insert ON public.outbox_events
    FOR INSERT
    TO pgapp_maint, pgapp_worker
    WITH CHECK (true);

CREATE POLICY outbox_events_maint_update ON public.outbox_events
    FOR UPDATE
    TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);

-- DELETE strictly limited to pgapp_maint (OutboxRepo.CleanupEvents on maintPool).
CREATE POLICY outbox_events_maint_delete ON public.outbox_events
    FOR DELETE
    TO pgapp_maint
    USING (true);

-- ── 5. Fail-closed post-condition verification ───────────────────────────────

DO $$
DECLARE
    tbl TEXT;
    r_role TEXT;
    r_target TEXT;
    r_owner TEXT;
    r_priv TEXT;
    r_sec BOOLEAN;
    r_force BOOLEAN;
    pol_count INTEGER;
    v_prop_expr CONSTANT TEXT :=
        '(property_id = (NULLIF(current_setting(''app.current_property_id''::text, true), ''''::text))::uuid)';
    v_payout_items_expr CONSTANT TEXT :=
        '(EXISTS ( SELECT 1 FROM payout_records pr WHERE ((pr.id = payout_record_items.payout_record_id) AND (pr.property_id = (NULLIF(current_setting(''app.current_property_id''::text, true), ''''::text))::uuid))))';
    v_tbl_privs CONSTANT TEXT[] := ARRAY[
        'SELECT', 'INSERT', 'UPDATE', 'DELETE',
        'TRUNCATE', 'REFERENCES', 'TRIGGER', 'MAINTAIN'
    ];
    v_col_privs CONSTANT TEXT[] := ARRAY[
        'SELECT', 'INSERT', 'UPDATE', 'REFERENCES'
    ];
    v_seq_privs CONSTANT TEXT[] := ARRAY[
        'USAGE', 'SELECT', 'UPDATE'
    ];
    v_denied_roles CONSTANT TEXT[] := ARRAY[
        'public',
        'pgapp_platform_ops',
        'pgapp_platform_ops_login',
        'pgapp_auth_writer',
        'pgapp_auth_lookup',
        'pgapp_recon_trigger_validator'
    ];
    v_denied_named_roles CONSTANT TEXT[] := ARRAY[
        'pgapp_platform_ops',
        'pgapp_platform_ops_login',
        'pgapp_auth_writer',
        'pgapp_auth_lookup',
        'pgapp_recon_trigger_validator'
    ];
    v_runtime_and_denied_roles CONSTANT TEXT[] := ARRAY[
        'pgapp_app',
        'pgapp_worker',
        'pgapp_maint',
        'pgapp_platform_ops',
        'pgapp_platform_ops_login',
        'pgapp_auth_writer',
        'pgapp_auth_lookup',
        'pgapp_recon_trigger_validator'
    ];
    v_all_tables CONSTANT TEXT[] := ARRAY[
        'financial_journal_entries',
        'outbox_events',
        'capital_transactions',
        'expense_payments',
        'payout_records',
        'payout_record_items'
    ];
    v_append_only_tables CONSTANT TEXT[] := ARRAY[
        'financial_journal_entries',
        'capital_transactions',
        'expense_payments',
        'payout_records',
        'payout_record_items'
    ];
BEGIN
    -- 5a. ENABLE + FORCE RLS on all 6 tables (target 2 + peer 4)
    FOREACH tbl IN ARRAY v_all_tables LOOP
        SELECT c.relrowsecurity, c.relforcerowsecurity
          INTO r_sec, r_force
          FROM pg_catalog.pg_class c
          JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public' AND c.relname = tbl;

        IF r_sec IS NOT TRUE OR r_force IS NOT TRUE THEN
            RAISE EXCEPTION 'migration 201 failed: %.% missing ENABLE/FORCE RLS (enabled=%, forced=%)',
                'public', tbl, r_sec, r_force;
        END IF;
    END LOOP;

    -- 5b. Role attributes, transitive pg_has_role() USAGE/SET checks, owner/BYPASSRLS non-escalation, & admin_option
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles
         WHERE rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
           AND (rolsuper OR rolbypassrls OR rolcanlogin)
    ) THEN
        RAISE EXCEPTION 'migration 201 failed: pgapp_app/pgapp_worker/pgapp_maint must be NOSUPERUSER NOBYPASSRLS NOLOGIN';
    END IF;

    -- Denied named roles must not USAGE or SET (directly or transitively) into app/worker/maint
    FOREACH r_role IN ARRAY v_denied_named_roles LOOP
        FOREACH r_target IN ARRAY ARRAY['pgapp_app', 'pgapp_worker', 'pgapp_maint'] LOOP
            IF pg_has_role(r_role, r_target, 'USAGE')
               OR pg_has_role(r_role, r_target, 'SET') THEN
                RAISE EXCEPTION 'migration 201 failed: denied role % can inherit or SET ROLE into %',
                    r_role, r_target;
            END IF;
        END LOOP;
    END LOOP;

    -- Dynamic actual table-owner escalation check (resolved from pg_class.relowner, never hardcoded)
    FOREACH tbl IN ARRAY v_all_tables LOOP
        SELECT pg_catalog.pg_get_userbyid(c.relowner)
          INTO r_owner
          FROM pg_catalog.pg_class c
          JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public' AND c.relname = tbl;

        FOREACH r_role IN ARRAY v_runtime_and_denied_roles LOOP
            IF r_role <> r_owner
               AND (pg_has_role(r_role, r_owner, 'USAGE') OR pg_has_role(r_role, r_owner, 'SET')) THEN
                RAISE EXCEPTION 'migration 201 failed: role % can inherit or SET ROLE into owner % of public.%',
                    r_role, r_owner, tbl;
            END IF;
        END LOOP;
    END LOOP;

    -- No runtime/denied role may inherit or SET ROLE into any other BYPASSRLS or SUPERUSER role
    FOR r_target IN
        SELECT rolname FROM pg_catalog.pg_roles
         WHERE (rolbypassrls OR rolsuper)
    LOOP
        FOREACH r_role IN ARRAY v_runtime_and_denied_roles LOOP
            IF r_role <> r_target
               AND (pg_has_role(r_role, r_target, 'USAGE') OR pg_has_role(r_role, r_target, 'SET')) THEN
                RAISE EXCEPTION 'migration 201 failed: role % can inherit or SET ROLE into privileged role %',
                    r_role, r_target;
            END IF;
        END LOOP;
    END LOOP;

    -- pgapp_app must not elevate into pgapp_worker or pgapp_maint
    FOREACH r_target IN ARRAY ARRAY['pgapp_worker', 'pgapp_maint'] LOOP
        IF pg_has_role('pgapp_app', r_target, 'USAGE')
           OR pg_has_role('pgapp_app', r_target, 'SET') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_app can inherit or SET ROLE into %', r_target;
        END IF;
    END LOOP;

    -- pgapp_worker and pgapp_maint: SET into pgapp_app allowed (inherit=false, set=true); no cross-elevation
    FOREACH r_role IN ARRAY ARRAY['pgapp_worker', 'pgapp_maint'] LOOP
        IF pg_has_role(r_role, 'pgapp_app', 'USAGE') THEN
            RAISE EXCEPTION 'migration 201 failed: % must not passively inherit pgapp_app (USAGE=true)', r_role;
        END IF;
        IF NOT pg_has_role(r_role, 'pgapp_app', 'SET') THEN
            RAISE EXCEPTION 'migration 201 failed: % missing expected SET ROLE capability into pgapp_app', r_role;
        END IF;
    END LOOP;

    IF pg_has_role('pgapp_worker', 'pgapp_maint', 'USAGE')
       OR pg_has_role('pgapp_worker', 'pgapp_maint', 'SET')
       OR pg_has_role('pgapp_maint', 'pgapp_worker', 'USAGE')
       OR pg_has_role('pgapp_maint', 'pgapp_worker', 'SET') THEN
        RAISE EXCEPTION 'migration 201 failed: pgapp_worker and pgapp_maint must not hold membership in each other';
    END IF;

    -- No unexpected ADMIN OPTION on pgapp_app, pgapp_worker, pgapp_maint
    IF EXISTS (
        SELECT 1
          FROM pg_catalog.pg_auth_members am
          JOIN pg_catalog.pg_roles r ON r.oid = am.roleid
          JOIN pg_catalog.pg_roles m ON m.oid = am.member
         WHERE r.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
           AND am.admin_option IS TRUE
           AND NOT (m.rolsuper OR m.rolname = CURRENT_USER)
    ) THEN
        RAISE EXCEPTION 'migration 201 failed: unexpected role holds ADMIN OPTION on pgapp_app/pgapp_worker/pgapp_maint';
    END IF;

    -- 5c. Denied principals: zero effective table, column, and sequence privileges (incl. MAINTAIN & WITH GRANT OPTION)
    FOREACH r_role IN ARRAY v_denied_roles LOOP
        FOREACH tbl IN ARRAY v_all_tables LOOP
            FOREACH r_priv IN ARRAY v_tbl_privs LOOP
                IF has_table_privilege(r_role, 'public.' || tbl, r_priv)
                   OR has_table_privilege(r_role, 'public.' || tbl, r_priv || ' WITH GRANT OPTION') THEN
                    RAISE EXCEPTION 'migration 201 failed: denied role % retains table % (or grant option) on public.%',
                        r_role, r_priv, tbl;
                END IF;
            END LOOP;

            FOREACH r_priv IN ARRAY v_col_privs LOOP
                IF has_any_column_privilege(r_role, 'public.' || tbl, r_priv)
                   OR has_any_column_privilege(r_role, 'public.' || tbl, r_priv || ' WITH GRANT OPTION') THEN
                    RAISE EXCEPTION 'migration 201 failed: denied role % retains column % (or grant option) on public.%',
                        r_role, r_priv, tbl;
                END IF;
            END LOOP;
        END LOOP;

        FOREACH r_priv IN ARRAY v_seq_privs LOOP
            IF has_sequence_privilege(r_role, 'public.outbox_events_id_seq', r_priv)
               OR has_sequence_privilege(r_role, 'public.outbox_events_id_seq', r_priv || ' WITH GRANT OPTION') THEN
                RAISE EXCEPTION 'migration 201 failed: denied role % retains sequence % (or grant option) on public.outbox_events_id_seq',
                    r_role, r_priv;
            END IF;
        END LOOP;
    END LOOP;

    -- 5d. outbox_events: pgapp_app table/column (SELECT, INSERT only; no grant options) & sequence (USAGE only; no grant options)
    FOREACH r_priv IN ARRAY v_tbl_privs LOOP
        IF r_priv IN ('SELECT', 'INSERT') THEN
            IF NOT has_table_privilege('pgapp_app', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_app missing % on public.outbox_events', r_priv;
            END IF;
        ELSE
            IF has_table_privilege('pgapp_app', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_app retains forbidden % on public.outbox_events', r_priv;
            END IF;
        END IF;
        IF has_table_privilege('pgapp_app', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_app retains GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_col_privs LOOP
        IF r_priv IN ('UPDATE', 'REFERENCES')
           AND has_any_column_privilege('pgapp_app', 'public.outbox_events', r_priv) THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_app retains column % on public.outbox_events', r_priv;
        END IF;
        IF has_any_column_privilege('pgapp_app', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_app retains column GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_seq_privs LOOP
        IF r_priv = 'USAGE' THEN
            IF NOT has_sequence_privilege('pgapp_app', 'public.outbox_events_id_seq', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_app missing USAGE on public.outbox_events_id_seq';
            END IF;
        ELSE
            IF has_sequence_privilege('pgapp_app', 'public.outbox_events_id_seq', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_app retains forbidden % on public.outbox_events_id_seq', r_priv;
            END IF;
        END IF;
        IF has_sequence_privilege('pgapp_app', 'public.outbox_events_id_seq', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_app retains GRANT OPTION for % on public.outbox_events_id_seq', r_priv;
        END IF;
    END LOOP;

    -- 5e. outbox_events: pgapp_worker (SELECT, INSERT, UPDATE only — DELETE DENIED)
    FOREACH r_priv IN ARRAY v_tbl_privs LOOP
        IF r_priv IN ('SELECT', 'INSERT', 'UPDATE') THEN
            IF NOT has_table_privilege('pgapp_worker', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_worker missing % on public.outbox_events', r_priv;
            END IF;
        ELSE
            IF has_table_privilege('pgapp_worker', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_worker retains forbidden % on public.outbox_events', r_priv;
            END IF;
        END IF;
        IF has_table_privilege('pgapp_worker', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_worker retains GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_col_privs LOOP
        IF r_priv = 'REFERENCES'
           AND has_any_column_privilege('pgapp_worker', 'public.outbox_events', r_priv) THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_worker retains column REFERENCES on public.outbox_events';
        END IF;
        IF has_any_column_privilege('pgapp_worker', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_worker retains column GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_seq_privs LOOP
        IF NOT has_sequence_privilege('pgapp_worker', 'public.outbox_events_id_seq', r_priv)
           OR has_sequence_privilege('pgapp_worker', 'public.outbox_events_id_seq', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_worker sequence invariant violated for % on public.outbox_events_id_seq',
                r_priv;
        END IF;
    END LOOP;

    -- 5f. outbox_events: pgapp_maint (SELECT, INSERT, UPDATE, DELETE only; no TRUNCATE/REFERENCES/TRIGGER/MAINTAIN/col REFERENCES or grant options)
    FOREACH r_priv IN ARRAY v_tbl_privs LOOP
        IF r_priv IN ('SELECT', 'INSERT', 'UPDATE', 'DELETE') THEN
            IF NOT has_table_privilege('pgapp_maint', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_maint missing % on public.outbox_events', r_priv;
            END IF;
        ELSE
            IF has_table_privilege('pgapp_maint', 'public.outbox_events', r_priv) THEN
                RAISE EXCEPTION 'migration 201 failed: pgapp_maint retains forbidden % on public.outbox_events', r_priv;
            END IF;
        END IF;
        IF has_table_privilege('pgapp_maint', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_maint retains GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_col_privs LOOP
        IF r_priv = 'REFERENCES'
           AND has_any_column_privilege('pgapp_maint', 'public.outbox_events', r_priv) THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_maint retains column REFERENCES on public.outbox_events';
        END IF;
        IF has_any_column_privilege('pgapp_maint', 'public.outbox_events', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_maint retains column GRANT OPTION for % on public.outbox_events', r_priv;
        END IF;
    END LOOP;

    FOREACH r_priv IN ARRAY v_seq_privs LOOP
        IF NOT has_sequence_privilege('pgapp_maint', 'public.outbox_events_id_seq', r_priv)
           OR has_sequence_privilege('pgapp_maint', 'public.outbox_events_id_seq', r_priv || ' WITH GRANT OPTION') THEN
            RAISE EXCEPTION 'migration 201 failed: pgapp_maint sequence invariant violated for % on public.outbox_events_id_seq',
                r_priv;
        END IF;
    END LOOP;

    -- 5g. financial_journal_entries & 4 peer append-only tables: app/worker/maint have SELECT, INSERT only (no column UPDATE/REFERENCES or grant options)
    FOREACH tbl IN ARRAY v_append_only_tables LOOP
        FOREACH r_role IN ARRAY ARRAY['pgapp_app', 'pgapp_worker', 'pgapp_maint'] LOOP
            FOREACH r_priv IN ARRAY v_tbl_privs LOOP
                IF r_priv IN ('SELECT', 'INSERT') THEN
                    IF NOT has_table_privilege(r_role, 'public.' || tbl, r_priv) THEN
                        RAISE EXCEPTION 'migration 201 failed: % missing % on public.%', r_role, r_priv, tbl;
                    END IF;
                ELSE
                    IF has_table_privilege(r_role, 'public.' || tbl, r_priv) THEN
                        RAISE EXCEPTION 'migration 201 failed: % retains forbidden % on public.%', r_role, r_priv, tbl;
                    END IF;
                END IF;
                IF has_table_privilege(r_role, 'public.' || tbl, r_priv || ' WITH GRANT OPTION') THEN
                    RAISE EXCEPTION 'migration 201 failed: % retains GRANT OPTION for % on public.%', r_role, r_priv, tbl;
                END IF;
            END LOOP;

            FOREACH r_priv IN ARRAY v_col_privs LOOP
                IF r_priv IN ('UPDATE', 'REFERENCES')
                   AND has_any_column_privilege(r_role, 'public.' || tbl, r_priv) THEN
                    RAISE EXCEPTION 'migration 201 failed: % retains column % on public.%', r_role, r_priv, tbl;
                END IF;
                IF has_any_column_privilege(r_role, 'public.' || tbl, r_priv || ' WITH GRANT OPTION') THEN
                    RAISE EXCEPTION 'migration 201 failed: % retains column GRANT OPTION for % on public.%', r_role, r_priv, tbl;
                END IF;
            END LOOP;
        END LOOP;
    END LOOP;

    -- 5h. Exact complete RLS policy inventory — exact canonical expressions & order-independent role arrays
    -- financial_journal_entries: exactly 4 policies
    SELECT count(*) INTO pol_count
      FROM pg_catalog.pg_policies
     WHERE schemaname = 'public' AND tablename = 'financial_journal_entries';
    IF pol_count <> 4 THEN
        RAISE EXCEPTION 'migration 201 failed: expected exactly 4 policies on financial_journal_entries, found %', pol_count;
    END IF;

    IF (SELECT count(*) FROM pg_catalog.pg_policies
         WHERE schemaname = 'public' AND tablename = 'financial_journal_entries'
           AND permissive = 'PERMISSIVE'
           AND (
               (policyname = 'financial_journal_entries_app_select' AND cmd = 'SELECT'
                AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = v_prop_expr
                AND with_check IS NULL)
            OR (policyname = 'financial_journal_entries_app_insert' AND cmd = 'INSERT'
                AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                AND qual IS NULL
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = v_prop_expr)
            OR (policyname = 'financial_journal_entries_maint_select' AND cmd = 'SELECT'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = v_prop_expr
                AND with_check IS NULL)
            OR (policyname = 'financial_journal_entries_maint_insert' AND cmd = 'INSERT'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND qual IS NULL
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = v_prop_expr)
           )) <> 4 THEN
        RAISE EXCEPTION 'migration 201 failed: financial_journal_entries policy inventory or expression mismatch';
    END IF;

    -- outbox_events: exactly 6 command-specific policies (DELETE = pgapp_maint only)
    SELECT count(*) INTO pol_count
      FROM pg_catalog.pg_policies
     WHERE schemaname = 'public' AND tablename = 'outbox_events';
    IF pol_count <> 6 THEN
        RAISE EXCEPTION 'migration 201 failed: expected exactly 6 policies on outbox_events, found %', pol_count;
    END IF;

    IF (SELECT count(*) FROM pg_catalog.pg_policies
         WHERE schemaname = 'public' AND tablename = 'outbox_events'
           AND permissive = 'PERMISSIVE'
           AND (
               (policyname = 'outbox_events_app_select' AND cmd = 'SELECT'
                AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = v_prop_expr
                AND with_check IS NULL)
            OR (policyname = 'outbox_events_app_insert' AND cmd = 'INSERT'
                AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                AND qual IS NULL
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = v_prop_expr)
            OR (policyname = 'outbox_events_maint_select' AND cmd = 'SELECT'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = 'true'
                AND with_check IS NULL)
            OR (policyname = 'outbox_events_maint_insert' AND cmd = 'INSERT'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND qual IS NULL
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = 'true')
            OR (policyname = 'outbox_events_maint_update' AND cmd = 'UPDATE'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = 'true'
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = 'true')
            OR (policyname = 'outbox_events_maint_delete' AND cmd = 'DELETE'
                AND roles @> ARRAY['pgapp_maint']::name[] AND roles <@ ARRAY['pgapp_maint']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = 'true'
                AND with_check IS NULL)
           )) <> 6 THEN
        RAISE EXCEPTION 'migration 201 failed: outbox_events policy inventory or expression mismatch';
    END IF;

    -- Peer 4 append-only tables: preserve existing policies, assert exact count (2 each) & canonical expressions
    FOREACH tbl IN ARRAY ARRAY['capital_transactions', 'expense_payments', 'payout_records'] LOOP
        SELECT count(*) INTO pol_count
          FROM pg_catalog.pg_policies
         WHERE schemaname = 'public' AND tablename = tbl;
        IF pol_count <> 2 THEN
            RAISE EXCEPTION 'migration 201 failed: expected exactly 2 policies on %, found %', tbl, pol_count;
        END IF;

        IF (SELECT count(*) FROM pg_catalog.pg_policies
             WHERE schemaname = 'public' AND tablename = tbl
               AND permissive = 'PERMISSIVE'
               AND (
                   (policyname = tbl || '_app' AND cmd = 'ALL'
                    AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                    AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = v_prop_expr
                    AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = v_prop_expr)
                OR (policyname = tbl || '_maint' AND cmd = 'ALL'
                    AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                    AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = 'true'
                    AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = 'true')
               )) <> 2 THEN
            RAISE EXCEPTION 'migration 201 failed: peer policy inventory or expression mismatch on %', tbl;
        END IF;
    END LOOP;

    SELECT count(*) INTO pol_count
      FROM pg_catalog.pg_policies
     WHERE schemaname = 'public' AND tablename = 'payout_record_items';
    IF pol_count <> 2 THEN
        RAISE EXCEPTION 'migration 201 failed: expected exactly 2 policies on payout_record_items, found %', pol_count;
    END IF;

    IF (SELECT count(*) FROM pg_catalog.pg_policies
         WHERE schemaname = 'public' AND tablename = 'payout_record_items'
           AND permissive = 'PERMISSIVE'
           AND (
               (policyname = 'payout_record_items_app' AND cmd = 'ALL'
                AND roles @> ARRAY['pgapp_app']::name[] AND roles <@ ARRAY['pgapp_app']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = v_payout_items_expr
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = v_payout_items_expr)
            OR (policyname = 'payout_record_items_maint' AND cmd = 'ALL'
                AND roles @> ARRAY['pgapp_maint','pgapp_worker']::name[] AND roles <@ ARRAY['pgapp_maint','pgapp_worker']::name[]
                AND regexp_replace(btrim(qual), '\s+', ' ', 'g') = 'true'
                AND regexp_replace(btrim(with_check), '\s+', ' ', 'g') = 'true')
           )) <> 2 THEN
        RAISE EXCEPTION 'migration 201 failed: peer policy inventory or expression mismatch on payout_record_items';
    END IF;
END $$;
