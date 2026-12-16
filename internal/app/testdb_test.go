package app

import (
	"testing"

	"solar-planner/internal/dbtest"
)

// newDSN is a fresh test database's connection string, for tests that open
// it more than once (the web and the cron process sharing one database).
func newDSN(t *testing.T) string {
	t.Helper()
	_, dsn := dbtest.NewWithURL(t)
	return dsn
}
