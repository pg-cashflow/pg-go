SET LOCAL lock_timeout = '5s';

-- Migration 182: Reconcile credited unmatched receipts in ledger_unposted_payments() (M-3 follow-up #1).
-- Forward-only update to ledger_unposted_payments() introduced in migration 044.
-- Does not modify historical migration 044.
--
-- Rationale:
-- ResolveUnmatchedReceiptAsCredit (PaymentID != nil branch) preserves the legacy
-- payments.is_unapplied = false transition while enqueueing payment_mirror with
-- IsUnapplied = true (source_type = 'unapplied_payment'). Accept 'unapplied_payment'
-- for an is_unapplied = false payment ONLY when it is linked via exact payment_id to
-- a resolved unmatched_gateway_receipts row with resolution_action = 'applied_as_credit'
-- and matching property_id, tenant_id, and amount_paise.

CREATE OR REPLACE FUNCTION ledger_unposted_payments(
  p_property uuid DEFAULT NULL,
  p_from timestamptz DEFAULT '-infinity',
  p_to   timestamptz DEFAULT 'infinity',
  p_grace interval DEFAULT '15 minutes'
) RETURNS TABLE (payment_id uuid, property_id uuid, matched_by text, amount_paise bigint,
                 matched_at timestamptz, is_unapplied boolean, expected_source_type text) AS $$
  SELECT p.id,
         COALESCE(d.property_id, t.property_id),
         p.matched_by::text,
         p.amount::bigint,
         p.matched_at,
         p.is_unapplied,
         CASE WHEN p.is_unapplied THEN 'unapplied_payment' ELSE 'payment' END
    FROM payments p
    JOIN tenants t   ON t.id = p.tenant_id
    LEFT JOIN dues d ON d.id = p.due_id
   WHERE p.amount > 0
     AND p.matched_at >= p_from AND p.matched_at < p_to
     AND p.created_at < now() - p_grace
     AND (p_property IS NULL OR COALESCE(d.property_id, t.property_id) = p_property)
     AND NOT EXISTS (
           SELECT 1 FROM financial_journal_entries j
            WHERE j.source_id = p.id
              AND (
                j.source_type = CASE WHEN p.is_unapplied THEN 'unapplied_payment' ELSE 'payment' END
                OR (
                  NOT p.is_unapplied
                  AND j.source_type = 'unapplied_payment'
                  AND EXISTS (
                    SELECT 1 FROM unmatched_gateway_receipts ugr
                     WHERE ugr.payment_id = p.id
                       AND ugr.status = 'resolved'
                       AND ugr.resolution_action = 'applied_as_credit'
                       AND ugr.property_id = COALESCE(d.property_id, t.property_id)
                       AND ugr.tenant_id = p.tenant_id
                       AND ugr.amount_paise = p.amount::bigint
                  )
                )
              )
         )
   ORDER BY p.matched_at;
$$ LANGUAGE sql STABLE;
