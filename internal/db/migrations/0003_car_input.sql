-- The plugged-in car as the plan sees it. The chargers and the Mercedes state
-- of charge are only in the memory of the web server that runs the car loop,
-- so a plan built by a job (fetch-prices, plan, plan-check) dropped the car.
-- The loop stores them here and other processes trust the row only while it
-- is fresh. A new table: the previous release does not see it.
CREATE TABLE car_input (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	plugged INTEGER          NOT NULL,
	soc     DOUBLE PRECISION,                    -- percent; NULL = unknown
	max_soc DOUBLE PRECISION NOT NULL DEFAULT 0, -- the car's charge limit; 0 = unknown
	updated BIGINT           NOT NULL            -- unix milliseconds
);
