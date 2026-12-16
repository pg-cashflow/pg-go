-- Migration 159: Enforce column-level UPDATE grants on users for pgapp_maint
-- PostgreSQL ignores column-level REVOKE UPDATE (role) when table-level UPDATE
-- is already granted; revoke table-level UPDATE and grant only non-role columns.

REVOKE UPDATE ON users FROM pgapp_maint;
GRANT UPDATE (phone, tenant_id, property_id, last_login_at, firebase_uid, email, token_version, disabled_at, profile) ON users TO pgapp_maint;
