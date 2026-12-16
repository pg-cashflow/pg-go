-- Seed Firebase test phone as a property owner so POST /auth/firebase can issue a JWT.
-- Synthetic local-only test number: +910000000000 / OTP 123456
-- Idempotent: inserts only if no property already has this owner_phone.
-- DEVINV01 is local-only. Do not use this invite in production; owners rotate invite_code via the API.

INSERT INTO properties (name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_mode)
SELECT
  'Dev PG',
  'Local development',
  '+910000000000',
  'dev@upi',
  'Dev Owner',
  'dev@example.com',
  'DEVINV01',
  'manual'
WHERE NOT EXISTS (
  SELECT 1 FROM properties WHERE owner_phone = '+910000000000'
);
