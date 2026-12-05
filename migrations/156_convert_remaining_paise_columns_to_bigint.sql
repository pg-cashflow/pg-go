SET lock_timeout = '5s';

-- Migration 156 (C6-03): Safely widen the remaining 4 INT/INTEGER *_paise columns
-- (introduced in migration 006) to BIGINT to align with the int64 money model.
-- Idempotent: each ALTER COLUMN only runs if data_type <> 'bigint'.

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'property_gamification_settings'
          AND column_name = 'point_value_paise'
          AND data_type <> 'bigint'
    ) THEN
        ALTER TABLE property_gamification_settings
            ALTER COLUMN point_value_paise TYPE BIGINT USING point_value_paise::BIGINT;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'property_gamification_settings'
          AND column_name = 'monthly_budget_paise'
          AND data_type <> 'bigint'
    ) THEN
        ALTER TABLE property_gamification_settings
            ALTER COLUMN monthly_budget_paise TYPE BIGINT USING monthly_budget_paise::BIGINT;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'property_gamification_settings'
          AND column_name = 'electricity_tariff_paise'
          AND data_type <> 'bigint'
    ) THEN
        ALTER TABLE property_gamification_settings
            ALTER COLUMN electricity_tariff_paise TYPE BIGINT USING electricity_tariff_paise::BIGINT;
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'vendor_inspections'
          AND column_name = 'penalty_paise'
          AND data_type <> 'bigint'
    ) THEN
        ALTER TABLE vendor_inspections
            ALTER COLUMN penalty_paise TYPE BIGINT USING penalty_paise::BIGINT;
    END IF;
END $$;
