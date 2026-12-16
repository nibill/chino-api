-- The home rows an account switched off (change 16.C28): the ids of the rows
-- that home leaves out, in the settings the account keeps on the server. An
-- empty list, which a person without a row has too, shows every row.
BEGIN;

ALTER TABLE account_settings
  ADD COLUMN IF NOT EXISTS home_rows_hidden TEXT[] NOT NULL DEFAULT '{}';

COMMIT;
