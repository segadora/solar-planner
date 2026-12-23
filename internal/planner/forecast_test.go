package planner

import (
	"testing"
	"time"

	"solar-planner/internal/evopt/evopttest"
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
	svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t), Prices: func(from, to time.Time) ([]prices.Price, error) {
		var out []prices.Price
		start := from.Truncate(30 * time.Minute)
		fcFrom = start.Add(2 * time.Hour)
		for t0 := start; t0.Before(start.Add(4 * time.Hour)); t0 = t0.Add(15 * time.Minute) {
			out = append(out, prices.Price{Start: t0, End: t0.Add(15 * time.Minute), Spot: 0.5, Total: 1,
				Forecast: !t0.Before(fcFrom)})
		}
		return out, nil
	}}, store)
	doc, err := svc.Build(50, true, CarInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !doc.ForecastFrom.Equal(fcFrom) {
		t.Fatalf("ForecastFrom = %v, want %v", doc.ForecastFrom, fcFrom)
	}
}

// A car without a ready-by time charges at published prices even when the
// forecast is cheaper; with only forecast prices it takes the cheapest.
func TestCarWithoutDeadlinePrefersPublishedPrices(t *testing.T) {
	st := DefaultSettings()
	st.CarCapacityKWh, st.CarMaxKW, st.CarReadyBy = 50, 10, ""
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name         string
		forecastFrom int
		want         int
	}{{"published first", 4, 2}, {"only forecast", 0, 6}} {
		var slots []Slot
		for i, buy := range []float64{3, 3, 2, 3, 3, 3, 1, 3} {
			at := now.Add(time.Duration(i) * 30 * time.Minute)
			slots = append(slots, Slot{Start: at, End: at.Add(30 * time.Minute), Hours: 0.5, Buy: buy, Forecast: i >= c.forecastFrom})
		}
		planCar(st, slots, 5, 50, now, false)
		for i, s := range slots {
			if (s.CarKW > 0) != (i == c.want) {
				t.Errorf("%s: slot %d charges the car with %v kW, want only slot %d", c.name, i, s.CarKW, c.want)
			}
		}
	}
}
