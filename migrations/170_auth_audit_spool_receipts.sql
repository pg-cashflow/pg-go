-- Migration 170: Transactional spool receipts for atomic auth audit fallback (F-07A / F-07C)
CREATE TABLE IF NOT EXISTS auth_audit_spool_receipts (
    event_id UUID PRIMARY KEY,
    event_type TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

GRANT SELECT, INSERT, DELETE ON auth_audit_spool_receipts TO pgapp_app, pgapp_maint;
