-- migrate:no-transaction
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_payments_property_batch_ref
    ON public.payments (property_id, batch_ref)
    WHERE batch_ref IS NOT NULL;
