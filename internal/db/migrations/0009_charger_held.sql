-- The stop button's word in charging mode "surplus": no charge until the car
-- is unplugged or the mode is chosen again, also after a restart. The previous
-- release ignores the column.
ALTER TABLE charger_state ADD COLUMN held BOOLEAN NOT NULL DEFAULT FALSE;
