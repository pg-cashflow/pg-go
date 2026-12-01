-- 148_journal_period_lock_advisory.sql
--
-- Serialize journal postings against period close / reopen (Control C-4).
-- Previously, SaveTieOut / ReopenTieOut acquired pg_advisory_xact_lock on
-- ('ledger-period:' || property_id || ':' || period_month), but
-- trg_journal_period_lock() checked period_tie_outs without acquiring the
-- same lock, allowing a concurrent INSERT into financial_journal_entries to
-- observe status='open' and commit after the period was closed.

SET lock_timeout = '5s';

CREATE OR REPLACE FUNCTION trg_journal_period_lock() RETURNS trigger AS $$
DECLARE
  v_period text := to_char(NEW.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM');
BEGIN
  PERFORM pg_advisory_xact_lock(
    hashtext(format('ledger-period:%s:%s', NEW.property_id::text, v_period))
  );

  IF EXISTS (
    SELECT 1 FROM period_tie_outs t
     WHERE t.property_id  = NEW.property_id
       AND t.period_month = v_period
       AND t.status       = 'closed'
  ) THEN
    IF COALESCE(current_setting('app.reopen_period', true), 'off') <> 'on' THEN
      RAISE EXCEPTION 'period % is closed for property %; cannot post %/% (%)',
        v_period, NEW.property_id, NEW.source_type, NEW.source_id, NEW.line_kind
        USING ERRCODE = 'LG001';
    END IF;
    PERFORM ledger_log_override('posting_into_closed_period', NEW.property_id, v_period,
      format('posted %s/%s line_kind=%s dr=%s cr=%s',
             NEW.source_type, NEW.source_id, NEW.line_kind, NEW.debit_paise, NEW.credit_paise));
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;
