-- Migration 193: Immutable verified_legal_name on public.kyc_verification (F-P1-16).
--
-- Purpose:
--   1. Store the verified legal name immutably on kyc_verification at verification time
--      so bank-account penny-drop matching never relies on mutable tenants.name.
--   2. Legacy verified rows retain verified_legal_name = NULL and fail closed until
--      re-verified or manually reviewed.
--   3. Enforce DB-level immutability once status = 'verified' and verified_legal_name IS NOT NULL.

SET LOCAL lock_timeout = '5s';

ALTER TABLE public.kyc_verification
  ADD COLUMN IF NOT EXISTS verified_legal_name TEXT;

CREATE OR REPLACE FUNCTION public.trg_kyc_verified_legal_name_immutable() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF OLD.status = 'verified'
     AND OLD.verified_legal_name IS NOT NULL
     AND NEW.verified_legal_name IS DISTINCT FROM OLD.verified_legal_name THEN
    RAISE EXCEPTION 'verified_legal_name is immutable after KYC verification'
      USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_kyc_verified_legal_name_immutable ON public.kyc_verification;
CREATE TRIGGER trg_kyc_verified_legal_name_immutable
  BEFORE UPDATE ON public.kyc_verification
  FOR EACH ROW EXECUTE FUNCTION public.trg_kyc_verified_legal_name_immutable();
