-- Migration 200: Durable operational alert incident tracking (REF-01)
-- Tracks global operational incidents (e.g., stale non-terminal refunds missing refund_reference)
-- across worker replicas and process restarts with atomic DB-backed deduplication, cooldown,
-- severity escalation, and resolution timestamps.

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS public.operational_alert_incidents (
    incident_key           TEXT PRIMARY KEY,
    status                 TEXT NOT NULL CHECK (status IN ('OPEN', 'RESOLVED')),
    severity               TEXT NOT NULL CHECK (severity IN ('INFO', 'WARN', 'CRITICAL')),
    first_seen_at          TIMESTAMPTZ NOT NULL,
    last_seen_at           TIMESTAMPTZ NOT NULL,
    affected_count         INTEGER NOT NULL CHECK (affected_count >= 0),
    oldest_affected_at     TIMESTAMPTZ,
    last_notified_at       TIMESTAMPTZ,
    next_notify_at         TIMESTAMPTZ,
    last_notified_severity TEXT CHECK (last_notified_severity IS NULL OR last_notified_severity IN ('INFO', 'WARN', 'CRITICAL')),
    resolved_at            TIMESTAMPTZ,
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE public.operational_alert_incidents ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.operational_alert_incidents FORCE ROW LEVEL SECURITY;

REVOKE ALL ON TABLE public.operational_alert_incidents FROM PUBLIC;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_app') THEN
        REVOKE ALL ON TABLE public.operational_alert_incidents FROM pgapp_app;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_worker') THEN
        REVOKE ALL ON TABLE public.operational_alert_incidents FROM pgapp_worker;
        GRANT SELECT, INSERT, UPDATE ON TABLE public.operational_alert_incidents TO pgapp_worker;

        DROP POLICY IF EXISTS operational_alert_incidents_worker_select ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_worker_select
            ON public.operational_alert_incidents FOR SELECT TO pgapp_worker
            USING (true);

        DROP POLICY IF EXISTS operational_alert_incidents_worker_insert ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_worker_insert
            ON public.operational_alert_incidents FOR INSERT TO pgapp_worker
            WITH CHECK (true);

        DROP POLICY IF EXISTS operational_alert_incidents_worker_update ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_worker_update
            ON public.operational_alert_incidents FOR UPDATE TO pgapp_worker
            USING (true) WITH CHECK (true);
    END IF;

    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_maint') THEN
        REVOKE ALL ON TABLE public.operational_alert_incidents FROM pgapp_maint;
        GRANT SELECT, INSERT, UPDATE ON TABLE public.operational_alert_incidents TO pgapp_maint;

        DROP POLICY IF EXISTS operational_alert_incidents_maint_select ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_maint_select
            ON public.operational_alert_incidents FOR SELECT TO pgapp_maint
            USING (true);

        DROP POLICY IF EXISTS operational_alert_incidents_maint_insert ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_maint_insert
            ON public.operational_alert_incidents FOR INSERT TO pgapp_maint
            WITH CHECK (true);

        DROP POLICY IF EXISTS operational_alert_incidents_maint_update ON public.operational_alert_incidents;
        CREATE POLICY operational_alert_incidents_maint_update
            ON public.operational_alert_incidents FOR UPDATE TO pgapp_maint
            USING (true) WITH CHECK (true);
    END IF;
END $$;
