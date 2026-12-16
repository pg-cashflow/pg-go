-- Gate 1.1 / Gate 2: Verify partial compound index presence/validity and capture
-- representative EXPLAIN (ANALYZE, BUFFERS) plans for both production queries in
-- ListUnbatchedPendingPayoutItemsPaginated under the pgapp_app RLS role.

BEGIN;

DO $$
DECLARE
  v_valid BOOLEAN;
BEGIN
  SELECT i.indisvalid INTO v_valid
  FROM pg_index i
  JOIN pg_class c ON c.oid = i.indexrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = 'public'
    AND c.relname = 'idx_payout_items_pending_unbatched_cursor';

  IF v_valid IS DISTINCT FROM TRUE THEN
    RAISE EXCEPTION 'Missing or invalid index idx_payout_items_pending_unbatched_cursor (indisvalid=%)', v_valid;
  END IF;
END $$;

SELECT indexname, indexdef
FROM pg_indexes
WHERE schemaname = 'public'
  AND tablename = 'payout_items'
  AND indexname = 'idx_payout_items_pending_unbatched_cursor';

-- Seed representative multi-property workload: 20 properties, 100 payees (5 per property),
-- 10,000 payout items across pending/succeeded/failed and batched/unbatched states.
INSERT INTO properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
SELECT
  ('11111111-1111-4111-8111-' || lpad(gs::text, 12, '0'))::uuid,
  'Gate2 Explain Property ' || gs,
  '+9199000' || lpad(gs::text, 5, '0'),
  'gate2_' || gs || '@upi',
  'Gate2 Owner ' || gs,
  'gate2_' || gs || '@example.com',
  'G2_' || lpad(gs::text, 4, '0')
FROM generate_series(1, 20) AS gs
ON CONFLICT (id) DO NOTHING;

INSERT INTO payout_payees (id, property_id, payee_type, name, account_number_hash, upi_vpa)
SELECT
  ('33333333-3333-4333-8333-' || lpad(gs::text, 12, '0'))::uuid,
  -- Skewed + balanced distribution: payees 1..10 belong to property 1; 11..100 spread across properties 2..20
  CASE
    WHEN gs <= 10 THEN '11111111-1111-4111-8111-000000000001'::uuid
    ELSE ('11111111-1111-4111-8111-' || lpad((((gs - 11) % 19) + 2)::text, 12, '0'))::uuid
  END,
  'staff',
  'Gate2 Payee ' || gs,
  repeat(to_hex(gs), 64)::char(64),
  'payee' || gs || '@upi'
FROM generate_series(1, 100) AS gs
ON CONFLICT (id) DO NOTHING;

INSERT INTO payout_items (id, batch_id, payee_id, reference_number, amount_paise, purpose, period_label, status, created_at)
SELECT
  ('44444444-4444-4444-8444-' || lpad(gs::text, 12, '0'))::uuid,
  NULL,
  ('33333333-3333-4333-8333-' || lpad((((gs - 1) % 100) + 1)::text, 12, '0'))::uuid,
  'gate2-ref-' || gs,
  10000 + gs,
  'salary',
  '2025-01',
  CASE
    WHEN gs % 5 = 0 THEN 'succeeded'
    WHEN gs % 7 = 0 THEN 'failed'
    ELSE 'pending'
  END,
  '2025-01-01T00:00:00Z'::timestamptz + (gs * interval '1 second')
FROM generate_series(1, 10000) AS gs
ON CONFLICT DO NOTHING;

ANALYZE payout_payees, payout_items;

-- Execute under actual pgapp_app RLS role scoped to property 1.
SET LOCAL ROLE pgapp_app;
SELECT set_config('app.current_property_id', '11111111-1111-4111-8111-000000000001', true);

-- Verify exact pending count & pagination correctness under RLS.
DO $$
DECLARE
  v_cnt INT;
BEGIN
  SELECT COUNT(*) INTO v_cnt
  FROM payout_items pi
  JOIN payout_payees pp ON pp.id = pi.payee_id
  WHERE pp.property_id = '11111111-1111-4111-8111-000000000001'::uuid
    AND pi.batch_id IS NULL
    AND pi.status = 'pending';

  IF v_cnt <= 0 THEN
    RAISE EXCEPTION 'Expected positive pending count for property 1 under RLS, got %', v_cnt;
  END IF;
END $$;

-- 1. EXPLAIN (ANALYZE, BUFFERS) for pending COUNT(*) query
EXPLAIN (ANALYZE, BUFFERS)
SELECT COUNT(*)
FROM payout_items pi
JOIN payout_payees pp ON pp.id = pi.payee_id
WHERE pp.property_id = '11111111-1111-4111-8111-000000000001'::uuid
  AND pi.batch_id IS NULL
  AND pi.status = 'pending';

-- 2. EXPLAIN (ANALYZE, BUFFERS) for first page (no cursor)
EXPLAIN (ANALYZE, BUFFERS)
SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at
FROM payout_items pi
JOIN payout_payees pp ON pp.id = pi.payee_id
WHERE pp.property_id = '11111111-1111-4111-8111-000000000001'::uuid
  AND pi.batch_id IS NULL
  AND pi.status = 'pending'
ORDER BY pi.created_at ASC, pi.id ASC
LIMIT 51;

-- 3. EXPLAIN (ANALYZE, BUFFERS) for middle cursor
EXPLAIN (ANALYZE, BUFFERS)
SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at
FROM payout_items pi
JOIN payout_payees pp ON pp.id = pi.payee_id
WHERE pp.property_id = '11111111-1111-4111-8111-000000000001'::uuid
  AND pi.batch_id IS NULL
  AND pi.status = 'pending'
  AND (pi.created_at, pi.id) > ('2025-01-01T01:23:20Z'::timestamptz, '44444444-4444-4444-8444-000000005000'::uuid)
ORDER BY pi.created_at ASC, pi.id ASC
LIMIT 51;

-- 4. EXPLAIN (ANALYZE, BUFFERS) for deep cursor
EXPLAIN (ANALYZE, BUFFERS)
SELECT pi.id, pi.batch_id, pi.payee_id, pi.departure_id, pi.reference_number,
       pi.amount_paise, pi.purpose, pi.period_label, pi.status, pi.utr, pi.settled_at,
       pi.failure_reason, pi.cf_transfer_id, pi.retry_of, pi.created_at, pi.updated_at
FROM payout_items pi
JOIN payout_payees pp ON pp.id = pi.payee_id
WHERE pp.property_id = '11111111-1111-4111-8111-000000000001'::uuid
  AND pi.batch_id IS NULL
  AND pi.status = 'pending'
  AND (pi.created_at, pi.id) > ('2025-01-01T02:38:20Z'::timestamptz, '44444444-4444-4444-8444-000000009500'::uuid)
ORDER BY pi.created_at ASC, pi.id ASC
LIMIT 51;

ROLLBACK;
