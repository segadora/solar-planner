package dbtest

import (
	"testing"

	"solar-planner/internal/db"
)

// A test database has every migration applied.
func TestNew(t *testing.T) {
	d := New(t)
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(db.Migrations()) {
		t.Fatalf("migrations: %d %v, want %d", n, err, len(db.Migrations()))
	}
}
