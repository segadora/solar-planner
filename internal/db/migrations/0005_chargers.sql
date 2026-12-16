-- The chargers a bridge has reported. A process without the bridge's
-- connection (the jobs, or the web server just after a restart) knows from
-- this that there is a charger. A new table: the previous release does not see
-- it.
CREATE TABLE chargers (
	id      TEXT PRIMARY KEY,
	name    TEXT   NOT NULL DEFAULT '',
	seen_at BIGINT NOT NULL -- unix ms a bridge last reported it first or anew
);
