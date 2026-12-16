package planner

import (
	"testing"
	"time"

	"solar-planner/internal/prices"
)

// A plan built on prices that end in Carnot's forecast records where the
// forecast starts.
func TestBuildRecordsForecastFrom(t *testing.T) {
	store := socTestStore(t)
	if err := store.SaveSettings(DefaultSettings()); err != nil {
		t.Fatal(err)
	}
	var fcFrom time.Time
	svc := NewService(Config{Location: time.UTC, Prices: func(from, to time.Time) ([]prices.Price, error) {
		var out []prices.Price
		start := from.Truncate(30 * time.Minute)
		fcFrom = start.Add(2 * time.Hour)
		for t0 := start; t0.Before(start.Add(4 * time.Hour)); t0 = t0.Add(15 * time.Minute) {
			out = append(out, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Spot: 0.5, Total: 1,
				Forecast: !t0.Before(fcFrom)})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(50, true, LoadFirst, CarInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !doc.ForecastFrom.Equal(fcFrom) {
		t.Fatalf("ForecastFrom = %v, want %v", doc.ForecastFrom, fcFrom)
	}
}
