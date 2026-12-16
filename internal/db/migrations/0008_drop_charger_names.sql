-- Charger names were taken out again before they were released: nothing reads
-- or writes the column 0007 added. The released versions never used it.
ALTER TABLE chargers DROP COLUMN IF EXISTS custom_name;
