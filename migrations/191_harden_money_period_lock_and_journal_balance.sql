-- Migration 191: Harden money-table closed-period lock (F-P1-02), override GUC role enforcement
-- (Check A), and double-entry balance trigger (F-P1-03).
--
-- Check A (Privilege enforcement on override GUCs):
--   1. Introduce public.pg_ledger_caller_is_maint() explicitly declared SECURITY INVOKER with
--      fixed search_path = pg_catalog, public, pg_temp, returning TRUE only for pgapp_maint or a
--      PostgreSQL superuser (via pg_catalog.pg_roles). Runtime roles (pgapp_app, pgapp_worker,
--      pgapp_platform_ops) can NEVER bypass closed-period or immutability controls via set_config().
--   2. Gate app.reopen_period and app.ledger_maintenance on public.pg_ledger_caller_is_maint()
--      across trg_money_period_lock_and_serialize(), trg_journal_period_lock(),
--      trg_tieout_closed_frozen(), and trg_journal_append_only() (all explicitly SECURITY INVOKER
--      with fixed search_path and schema-qualified objects).
--
-- F-P1-02:
--   1. Check BOTH OLD and NEW periods on UPDATE, and OLD period on DELETE, so updating a row's
--      timestamp out of a closed month or deleting a row inside a closed month cannot bypass LG001.
--   2. Log every authorized closed-period override via public.ledger_log_override(...).
--   3. Expand all 4 money-table period lock triggers to BEFORE INSERT OR UPDATE OR DELETE.
--
-- F-P1-03:
--   1. Update trg_journal_balanced() to branch on TG_OP = 'DELETE' (reading OLD.* vs NEW.*)
--      so partial maintenance deletes cannot leave an unbalanced ledger.
--   2. Recreate CONSTRAINT TRIGGER trg_journal_balanced as AFTER INSERT OR DELETE
--      DEFERRABLE INITIALLY DEFERRED.

SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION public.pg_ledger_caller_is_maint() RETURNS BOOLEAN
LANGUAGE plpgsql
STABLE
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_is_super BOOLEAN := FALSE;
BEGIN
  IF current_user = 'pgapp_maint' THEN
    RETURN TRUE;
  END IF;
  SELECT COALESCE(rolsuper, FALSE)
    INTO v_is_super
    FROM pg_catalog.pg_roles
   WHERE rolname = current_user;
  RETURN COALESCE(v_is_super, FALSE);
END;
$$;

CREATE OR REPLACE FUNCTION public.trg_money_period_lock_and_serialize() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_new_prop   UUID;
  v_new_time   TIMESTAMPTZ;
  v_new_period TEXT;
  v_old_prop   UUID;
  v_old_time   TIMESTAMPTZ;
  v_old_period TEXT;
BEGIN
  IF TG_OP IN ('INSERT', 'UPDATE') THEN
    IF TG_TABLE_NAME = 'payments' THEN
      v_new_prop := NEW.property_id;
      v_new_time := COALESCE(NEW.matched_at, NEW.created_at);
    ELSIF TG_TABLE_NAME = 'gateway_refunds' THEN
      v_new_prop := NEW.property_id;
      v_new_time := NEW.created_at;
    ELSIF TG_TABLE_NAME = 'refund_allocations' THEN
      SELECT r.property_id, r.created_at INTO v_new_prop, v_new_time
        FROM public.gateway_refunds r WHERE r.id = NEW.refund_id;
    ELSIF TG_TABLE_NAME = 'financial_corrections' THEN
      v_new_prop := NEW.property_id;
      v_new_time := NEW.created_at;
    END IF;

    IF v_new_prop IS NOT NULL AND v_new_time IS NOT NULL THEN
      v_new_period := to_char(v_new_time AT TIME ZONE 'UTC', 'YYYY-MM');

      PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext(format('ledger-period:%s:%s', v_new_prop, v_new_period)));

      IF EXISTS (
        SELECT 1 FROM public.period_tie_outs t
         WHERE t.property_id  = v_new_prop
           AND t.period_month = v_new_period
           AND t.status       = 'closed'
      ) THEN
        IF NOT (COALESCE(pg_catalog.current_setting('app.reopen_period', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
          RAISE EXCEPTION 'period % is closed for property %; cannot modify %',
            v_new_period, v_new_prop, TG_TABLE_NAME
            USING ERRCODE = 'LG001';
        END IF;
        PERFORM public.ledger_log_override(
          'money_table_closed_period_override',
          v_new_prop,
          v_new_period,
          format('%s on %s (NEW period)', TG_OP, TG_TABLE_NAME)
        );
      END IF;
    END IF;
  END IF;

  IF TG_OP IN ('UPDATE', 'DELETE') THEN
    IF TG_TABLE_NAME = 'payments' THEN
      v_old_prop := OLD.property_id;
      v_old_time := COALESCE(OLD.matched_at, OLD.created_at);
    ELSIF TG_TABLE_NAME = 'gateway_refunds' THEN
      v_old_prop := OLD.property_id;
      v_old_time := OLD.created_at;
    ELSIF TG_TABLE_NAME = 'refund_allocations' THEN
      SELECT r.property_id, r.created_at INTO v_old_prop, v_old_time
        FROM public.gateway_refunds r WHERE r.id = OLD.refund_id;
    ELSIF TG_TABLE_NAME = 'financial_corrections' THEN
      v_old_prop := OLD.property_id;
      v_old_time := OLD.created_at;
    END IF;

    IF v_old_prop IS NOT NULL AND v_old_time IS NOT NULL THEN
      v_old_period := to_char(v_old_time AT TIME ZONE 'UTC', 'YYYY-MM');

      IF TG_OP = 'DELETE'
         OR v_old_prop IS DISTINCT FROM v_new_prop
         OR v_old_period IS DISTINCT FROM v_new_period THEN
        PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext(format('ledger-period:%s:%s', v_old_prop, v_old_period)));

        IF EXISTS (
          SELECT 1 FROM public.period_tie_outs t
           WHERE t.property_id  = v_old_prop
             AND t.period_month = v_old_period
             AND t.status       = 'closed'
        ) THEN
          IF NOT (COALESCE(pg_catalog.current_setting('app.reopen_period', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
            RAISE EXCEPTION 'period % is closed for property %; cannot modify %',
              v_old_period, v_old_prop, TG_TABLE_NAME
              USING ERRCODE = 'LG001';
          END IF;
          PERFORM public.ledger_log_override(
            'money_table_closed_period_override',
            v_old_prop,
            v_old_period,
            format('%s on %s (OLD period)', TG_OP, TG_TABLE_NAME)
          );
        END IF;
      END IF;
    END IF;
  END IF;

  IF TG_OP = 'DELETE' THEN
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_payments_period_lock ON public.payments;
CREATE TRIGGER trg_payments_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON public.payments
  FOR EACH ROW EXECUTE FUNCTION public.trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_gateway_refunds_period_lock ON public.gateway_refunds;
CREATE TRIGGER trg_gateway_refunds_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON public.gateway_refunds
  FOR EACH ROW EXECUTE FUNCTION public.trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_refund_allocations_period_lock ON public.refund_allocations;
CREATE TRIGGER trg_refund_allocations_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON public.refund_allocations
  FOR EACH ROW EXECUTE FUNCTION public.trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_financial_corrections_period_lock ON public.financial_corrections;
CREATE TRIGGER trg_financial_corrections_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON public.financial_corrections
  FOR EACH ROW EXECUTE FUNCTION public.trg_money_period_lock_and_serialize();

-- Check A: Gate trg_journal_period_lock() override on public.pg_ledger_caller_is_maint() (preserving 148 advisory lock).
CREATE OR REPLACE FUNCTION public.trg_journal_period_lock() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_period text := to_char(NEW.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM');
BEGIN
  PERFORM pg_catalog.pg_advisory_xact_lock(
    pg_catalog.hashtext(format('ledger-period:%s:%s', NEW.property_id::text, v_period))
  );

  IF EXISTS (
    SELECT 1 FROM public.period_tie_outs t
     WHERE t.property_id  = NEW.property_id
       AND t.period_month = v_period
       AND t.status       = 'closed'
  ) THEN
    IF NOT (COALESCE(pg_catalog.current_setting('app.reopen_period', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
      RAISE EXCEPTION 'period % is closed for property %; cannot post %/% (%)',
        v_period, NEW.property_id, NEW.source_type, NEW.source_id, NEW.line_kind
        USING ERRCODE = 'LG001';
    END IF;
    PERFORM public.ledger_log_override('posting_into_closed_period', NEW.property_id, v_period,
      format('posted %s/%s line_kind=%s dr=%s cr=%s',
             NEW.source_type, NEW.source_id, NEW.line_kind, NEW.debit_paise, NEW.credit_paise));
  END IF;
  RETURN NEW;
END;
$$;

-- Check A: Gate trg_tieout_closed_frozen() overrides (app.ledger_maintenance & app.reopen_period) on public.pg_ledger_caller_is_maint().
CREATE OR REPLACE FUNCTION public.trg_tieout_closed_frozen() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.status = 'closed' THEN
      IF NOT (COALESCE(pg_catalog.current_setting('app.ledger_maintenance', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
        RAISE EXCEPTION 'closed period % cannot be deleted', OLD.period_month
          USING ERRCODE = 'LG004';
      END IF;
      PERFORM public.ledger_log_override('closed_period_delete', OLD.property_id, OLD.period_month,
                                         'closed tie-out row deleted');
    END IF;
    RETURN OLD;
  END IF;

  IF OLD.status = 'closed' THEN
    IF NOT (COALESCE(pg_catalog.current_setting('app.reopen_period', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
      RAISE EXCEPTION 'period % is closed; reopen requires pgapp_maint with app.reopen_period = ''on''',
        OLD.period_month USING ERRCODE = 'LG004';
    END IF;
    PERFORM public.ledger_log_override(
      CASE WHEN NEW.status <> 'closed' THEN 'period_reopened' ELSE 'closed_period_modified' END,
      OLD.property_id, OLD.period_month,
      format('status %s -> %s, difference_paise %s -> %s',
             OLD.status, NEW.status, OLD.difference_paise, NEW.difference_paise));
  END IF;
  RETURN NEW;
END;
$$;

-- Check A: Gate trg_journal_append_only() maintenance DELETE override on public.pg_ledger_caller_is_maint().
CREATE OR REPLACE FUNCTION public.trg_journal_append_only() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF TG_OP = 'UPDATE' THEN
    RAISE EXCEPTION
      'financial_journal_entries is append-only (UPDATE blocked); post a reversing entry instead'
      USING ERRCODE = 'LG003';
  END IF;
  IF NOT (COALESCE(pg_catalog.current_setting('app.ledger_maintenance', true), 'off') = 'on' AND public.pg_ledger_caller_is_maint()) THEN
    RAISE EXCEPTION 'financial_journal_entries is append-only (DELETE blocked)'
      USING ERRCODE = 'LG003';
  END IF;
  PERFORM public.ledger_log_override('journal_delete', OLD.property_id,
    to_char(OLD.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM'),
    format('deleted %s/%s line_kind=%s dr=%s cr=%s',
           OLD.source_type, OLD.source_id, OLD.line_kind, OLD.debit_paise, OLD.credit_paise));
  RETURN OLD;
END;
$$;

-- F-P1-03: Enforce double-entry balance on both INSERT and DELETE.
CREATE OR REPLACE FUNCTION public.trg_journal_balanced() RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_prop     UUID;
  v_src_type TEXT;
  v_src_id   UUID;
  v_debit    BIGINT;
  v_credit   BIGINT;
BEGIN
  IF TG_OP = 'DELETE' THEN
    v_prop     := OLD.property_id;
    v_src_type := OLD.source_type;
    v_src_id   := OLD.source_id;
  ELSE
    v_prop     := NEW.property_id;
    v_src_type := NEW.source_type;
    v_src_id   := NEW.source_id;
  END IF;

  SELECT COALESCE(SUM(debit_paise), 0), COALESCE(SUM(credit_paise), 0)
    INTO v_debit, v_credit
    FROM public.financial_journal_entries
   WHERE source_type = v_src_type
     AND source_id   = v_src_id
     AND property_id = v_prop;

  IF v_debit <> v_credit THEN
    RAISE EXCEPTION 'unbalanced journal for %/% (property %): debit=% credit=%',
      v_src_type, v_src_id, v_prop, v_debit, v_credit
      USING ERRCODE = 'LG002';
  END IF;
  RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS trg_journal_balanced ON public.financial_journal_entries;
CREATE CONSTRAINT TRIGGER trg_journal_balanced
  AFTER INSERT OR DELETE ON public.financial_journal_entries
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION public.trg_journal_balanced();
