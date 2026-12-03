SET lock_timeout = '5s';

-- Migration 149: Forced Row Level Security on Remaining Property-Scoped Tables (F3)
-- Standard: ASD-STE100
-- Purpose:
--   Enable and force fail-closed property-scoped RLS on the 11 operational,
--   gamification, and search tables previously tracked in the RLS debt register.

DO $$
DECLARE
    tbl TEXT;
    tables TEXT[] := ARRAY[
        'hazards',
        'import_logs',
        'join_requests',
        'meal_rsvps',
        'menu_polls',
        'point_rules',
        'property_gamification_settings',
        'rewards_catalog',
        'search_documents',
        'vendor_inspections',
        'violations'
    ];
BEGIN
    FOREACH tbl IN ARRAY tables LOOP
        IF to_regclass('public.' || tbl) IS NOT NULL THEN
            EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', tbl);
            EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', tbl);

            EXECUTE format('DROP POLICY IF EXISTS %I ON %I', tbl || '_app', tbl);
            EXECUTE format(
                'CREATE POLICY %I ON %I FOR ALL TO pgapp_app ' ||
                'USING (property_id = NULLIF(current_setting(''app.current_property_id'', true), '''')::uuid) ' ||
                'WITH CHECK (property_id = NULLIF(current_setting(''app.current_property_id'', true), '''')::uuid)',
                tbl || '_app', tbl
            );

            EXECUTE format('DROP POLICY IF EXISTS %I ON %I', tbl || '_maint', tbl);
            EXECUTE format(
                'CREATE POLICY %I ON %I FOR ALL TO pgapp_maint, pgapp_worker ' ||
                'USING (true) WITH CHECK (true)',
                tbl || '_maint', tbl
            );
        END IF;
    END LOOP;
END $$;
