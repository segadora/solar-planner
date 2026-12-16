-- The cars, whatever their make: a bridge pushes each one's state over the API
-- (PUT /api/cars/{id}/state). The plan charges the default
-- car, and the planner settings' car fields mirror it. A new table: the
-- previous release does not see it.
CREATE TABLE cars (
	id           INTEGER GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name         TEXT             NOT NULL,
	capacity_kwh DOUBLE PRECISION NOT NULL DEFAULT 0, -- 0 = not planned
	max_kw       DOUBLE PRECISION NOT NULL DEFAULT 11,
	ready_by     TEXT             NOT NULL DEFAULT '', -- "HH:MM"; '' = no deadline
	is_default   BOOLEAN          NOT NULL DEFAULT FALSE,
	soc          DOUBLE PRECISION,                     -- percent; NULL = unknown
	max_soc      DOUBLE PRECISION NOT NULL DEFAULT 0,  -- the car's charge limit; 0 = unknown
	soc_at       BIGINT,                               -- unix ms the car measured soc
	seen_at      BIGINT                                -- unix ms of the last push
);
CREATE UNIQUE INDEX cars_one_default ON cars (is_default) WHERE is_default;
