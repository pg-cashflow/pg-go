SET lock_timeout = '5s';

-- Migration 150: Explicit property_owners Ownership Table (F4)
-- Standard: ASD-STE100
-- Purpose:
--   Replace implicit contact-string property ownership matching with an explicit
--   property_owners(property_id, user_id) join table, backfilled from existing
--   properties and owner users, with forced property-scoped RLS.

CREATE TABLE IF NOT EXISTS property_owners (
    property_id UUID NOT NULL REFERENCES properties(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (property_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_property_owners_user_id ON property_owners(user_id);

INSERT INTO property_owners (property_id, user_id)
SELECT DISTINCT p.id, u.id
FROM properties p
JOIN users u ON u.role = 'owner'
WHERE u.property_id = p.id
   OR (NULLIF(TRIM(p.owner_phone), '') IS NOT NULL AND u.phone = TRIM(p.owner_phone))
   OR (NULLIF(TRIM(p.owner_email), '') IS NOT NULL AND LOWER(TRIM(u.email)) = LOWER(TRIM(p.owner_email)))
ON CONFLICT (property_id, user_id) DO NOTHING;

ALTER TABLE property_owners ENABLE ROW LEVEL SECURITY;
ALTER TABLE property_owners FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS property_owners_app ON property_owners;
CREATE POLICY property_owners_app ON property_owners
    FOR ALL TO pgapp_app
    USING (property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid)
    WITH CHECK (property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid);

DROP POLICY IF EXISTS property_owners_maint ON property_owners;
CREATE POLICY property_owners_maint ON property_owners
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);
