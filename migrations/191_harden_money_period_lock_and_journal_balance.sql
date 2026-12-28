-- Migration 191: Harden money-table closed-period lock (F-P1-02) and double-entry balance trigger (F-P1-03).
--
-- F-P1-02:
--   1. Check BOTH OLD and NEW periods on UPDATE, and OLD period on DELETE, so updating a row's
--      timestamp out of a closed month or deleting a row inside a closed month cannot bypass LG001.
--   2. Log every closed-period override (when app.reopen_period = 'on') via ledger_log_override(...).
--   3. Expand all 4 money-table period lock triggers to BEFORE INSERT OR UPDATE OR DELETE.
--
-- F-P1-03:
--   1. Update trg_journal_balanced() to branch on TG_OP = 'DELETE' (reading OLD.* vs NEW.*)
--      so partial maintenance deletes cannot leave an unbalanced ledger.
--   2. Recreate CONSTRAINT TRIGGER trg_journal_balanced as AFTER INSERT OR DELETE
--      DEFERRABLE INITIALLY DEFERRED.

SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION trg_money_period_lock_and_serialize() RETURNS trigger AS $$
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
        FROM gateway_refunds r WHERE r.id = NEW.refund_id;
    ELSIF TG_TABLE_NAME = 'financial_corrections' THEN
      v_new_prop := NEW.property_id;
      v_new_time := NEW.created_at;
    END IF;

    IF v_new_prop IS NOT NULL AND v_new_time IS NOT NULL THEN
      v_new_period := to_char(v_new_time AT TIME ZONE 'UTC', 'YYYY-MM');

      PERFORM pg_advisory_xact_lock(hashtext(format('ledger-period:%s:%s', v_new_prop, v_new_period)));

      IF EXISTS (
        SELECT 1 FROM period_tie_outs t
         WHERE t.property_id  = v_new_prop
           AND t.period_month = v_new_period
           AND t.status       = 'closed'
      ) THEN
        IF COALESCE(current_setting('app.reopen_period', true), 'off') <> 'on' THEN
          RAISE EXCEPTION 'period % is closed for property %; cannot modify %',
            v_new_period, v_new_prop, TG_TABLE_NAME
            USING ERRCODE = 'LG001';
        END IF;
        PERFORM ledger_log_override(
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
        FROM gateway_refunds r WHERE r.id = OLD.refund_id;
    ELSIF TG_TABLE_NAME = 'financial_corrections' THEN
      v_old_prop := OLD.property_id;
      v_old_time := OLD.created_at;
    END IF;

    IF v_old_prop IS NOT NULL AND v_old_time IS NOT NULL THEN
      v_old_period := to_char(v_old_time AT TIME ZONE 'UTC', 'YYYY-MM');

      IF TG_OP = 'DELETE'
         OR v_old_prop IS DISTINCT FROM v_new_prop
         OR v_old_period IS DISTINCT FROM v_new_period THEN
        PERFORM pg_advisory_xact_lock(hashtext(format('ledger-period:%s:%s', v_old_prop, v_old_period)));

        IF EXISTS (
          SELECT 1 FROM period_tie_outs t
           WHERE t.property_id  = v_old_prop
             AND t.period_month = v_old_period
             AND t.status       = 'closed'
        ) THEN
          IF COALESCE(current_setting('app.reopen_period', true), 'off') <> 'on' THEN
            RAISE EXCEPTION 'period % is closed for property %; cannot modify %',
              v_old_period, v_old_prop, TG_TABLE_NAME
              USING ERRCODE = 'LG001';
          END IF;
          PERFORM ledger_log_override(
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
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_payments_period_lock ON payments;
CREATE TRIGGER trg_payments_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON payments
  FOR EACH ROW EXECUTE FUNCTION trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_gateway_refunds_period_lock ON gateway_refunds;
CREATE TRIGGER trg_gateway_refunds_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON gateway_refunds
  FOR EACH ROW EXECUTE FUNCTION trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_refund_allocations_period_lock ON refund_allocations;
CREATE TRIGGER trg_refund_allocations_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON refund_allocations
  FOR EACH ROW EXECUTE FUNCTION trg_money_period_lock_and_serialize();

DROP TRIGGER IF EXISTS trg_financial_corrections_period_lock ON financial_corrections;
CREATE TRIGGER trg_financial_corrections_period_lock
  BEFORE INSERT OR UPDATE OR DELETE ON financial_corrections
  FOR EACH ROW EXECUTE FUNCTION trg_money_period_lock_and_serialize();

-- F-P1-03: Enforce double-entry balance on both INSERT and DELETE.
CREATE OR REPLACE FUNCTION trg_journal_balanced() RETURNS trigger AS $$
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
    FROM financial_journal_entries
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
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_journal_balanced ON financial_journal_entries;
CREATE CONSTRAINT TRIGGER trg_journal_balanced
  AFTER INSERT OR DELETE ON financial_journal_entries
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION trg_journal_balanced();
