-- The name the owner gave a charger. It wins over the name the bridge reports,
-- which a bridge keeps sending. The previous release ignores the column.
ALTER TABLE chargers ADD COLUMN custom_name TEXT NOT NULL DEFAULT '';
