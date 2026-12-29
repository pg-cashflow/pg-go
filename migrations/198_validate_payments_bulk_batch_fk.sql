SET LOCAL lock_timeout = '5s';

ALTER TABLE public.payments
    VALIDATE CONSTRAINT chk_payment_batch_requires_property;

ALTER TABLE public.payments
    VALIDATE CONSTRAINT fk_payments_bulk_batch;
