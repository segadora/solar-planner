package app

import (
	"errors"
	"testing"
	"time"

	"solar-planner/internal/planner"
)

// The plan is made again only when published prices reach into the half
// hours it priced from Carnot's forecast.
func TestForecastPublished(t *testing.T) {
	fc := time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC)
	known := func(t time.Time, err error) func() (time.Time, error) {
		return func() (time.Time, error) { return t, err }
	}
	for _, tc := range []struct {
		name  string
		doc   planner.Doc
		known func() (time.Time, error)
		want  bool
	}{
		{"no forecast in the plan", planner.Doc{}, known(fc.Add(24*time.Hour), nil), false},
		{"forecast not published yet", planner.Doc{ForecastFrom: fc}, known(fc, nil), false},
		{"forecast published", planner.Doc{ForecastFrom: fc}, known(fc.Add(24*time.Hour), nil), true},
		{"known prices unreadable", planner.Doc{ForecastFrom: fc}, known(time.Time{}, errors.New("db")), false},
	} {
		if got := forecastPublished(&tc.doc, tc.known); got != tc.want {
			t.Errorf("%s: forecastPublished = %v, want %v", tc.name, got, tc.want)
		}
	}
}
