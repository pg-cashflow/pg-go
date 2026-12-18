-- C3-01: Precomputed versioned KYC identity hash candidates for pending manual reviews.
-- Allows multi-version duplicate screening without persisting raw identity PII (name, DOB, gender)
-- in kyc_verification.ocr_data. Rows are temporary and deleted transactionally upon approval,
-- rejection, expiry, or DPDP consent revocation.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS kyc_identity_hash_candidates (
    verification_id  UUID        NOT NULL REFERENCES kyc_verification(id) ON DELETE CASCADE,
    tenant_id        UUID        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    hash_key_version SMALLINT    NOT NULL CHECK (hash_key_version > 0),
    identity_hash    TEXT        NOT NULL CHECK (length(identity_hash) = 64),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (verification_id, hash_key_version)
);

CREATE INDEX IF NOT EXISTS idx_kyc_identity_hash_candidates_lookup
    ON kyc_identity_hash_candidates (hash_key_version, identity_hash);

CREATE INDEX IF NOT EXISTS idx_kyc_identity_hash_candidates_tenant
    ON kyc_identity_hash_candidates (tenant_id);

ALTER TABLE kyc_identity_hash_candidates ENABLE ROW LEVEL SECURITY;
ALTER TABLE kyc_identity_hash_candidates FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS kyc_identity_hash_candidates_app ON kyc_identity_hash_candidates;
CREATE POLICY kyc_identity_hash_candidates_app ON kyc_identity_hash_candidates
    FOR ALL TO pgapp_app
    USING (
        EXISTS (
            SELECT 1 FROM tenants t
            WHERE t.id = kyc_identity_hash_candidates.tenant_id
              AND t.property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM tenants t
            WHERE t.id = kyc_identity_hash_candidates.tenant_id
              AND t.property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS kyc_identity_hash_candidates_maint ON kyc_identity_hash_candidates;
CREATE POLICY kyc_identity_hash_candidates_maint ON kyc_identity_hash_candidates
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON kyc_identity_hash_candidates TO pgapp_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_maint') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON kyc_identity_hash_candidates TO pgapp_maint;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_worker') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON kyc_identity_hash_candidates TO pgapp_worker;
    END IF;
END $$;
