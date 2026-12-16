-- Each car can have a charger of its own: then only one car charges at a time,
-- and the plan is per car. The previous release ignores the column.
ALTER TABLE cars ADD COLUMN charger_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX cars_one_per_charger ON cars (charger_id) WHERE charger_id <> '';

-- The chargers as the web server's car loop last read them, for the jobs (the
-- plan and the fuse limit), which one runs the app's own charge, and which
-- cars are done until unplugged.
CREATE TABLE charger_state (
	charger_id TEXT PRIMARY KEY,
	mode       INTEGER NOT NULL,
	paused     BOOLEAN,
	done       BOOLEAN NOT NULL DEFAULT FALSE,
	session    BOOLEAN NOT NULL DEFAULT FALSE,
	manual     BOOLEAN NOT NULL DEFAULT FALSE, -- the start button's session
	updated    BIGINT  NOT NULL -- unix milliseconds
);
