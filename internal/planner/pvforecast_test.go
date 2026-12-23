package planner

import (
	"net/url"
	"testing"
	"time"

	"solar-planner/internal/evopt/evopttest"
	"solar-planner/internal/forecast"
	"solar-planner/internal/prices"
)

// The plan is built on the Solcast estimate the settings choose; P50 when
// nothing is chosen (settings saved before the choice existed).
func TestBuildUsesTheChosenPVForecast(t *testing.T) {
	for _, c := range []struct {
		choice string
		want   float64
	}{{"", 2}, {"p50", 2}, {"p10", 1}, {"p90", 3}} {
		st := DefaultSettings()
		st.PVForecast = c.choice
		store := socTestStore(t)
		if err := store.SaveSettings(st); err != nil {
			t.Fatal(err)
		}
		half := func(from, to time.Time, f func(t0 time.Time)) {
			for t0 := from.Truncate(30 * time.Minute); t0.Before(to); t0 = t0.Add(30 * time.Minute) {
				f(t0)
			}
		}
		svc := NewService(Config{Location: time.UTC, Optimizer: evopttest.New(t),
			Prices: func(from, to time.Time) (out []prices.Price, _ error) {
				half(from, to, func(t0 time.Time) {
					out = append(out, prices.Price{Start: t0, End: t0.Add(30 * time.Minute), Spot: 0.5, Total: 1})
				})
				return out, nil
			},
			PV: func(from, to time.Time) (out []forecast.Period, _ error) {
				half(from, to, func(t0 time.Time) {
					out = append(out, forecast.Period{PeriodEnd: t0.Add(30 * time.Minute),
						PVEstimate: 2, PVEstimate10: 1, PVEstimate90: 3})
				})
				return out, nil
			},
		}, store)
		doc, err := svc.Build(50, true, CarInput{})
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Slots) == 0 {
			t.Fatalf("%q: no slots", c.choice)
		}
		for _, s := range doc.Slots {
			if s.PV != c.want {
				t.Fatalf("%q: slot PV = %v, want %v", c.choice, s.PV, c.want)
			}
		}
	}
}

func TestPVForecastFromForm(t *testing.T) {
	form := func(v string) url.Values {
		f := url.Values{}
		for k, v := range map[string]string{
			"round_trip_eff": "90", "sell_fee": "0.05",
			"load_days": "14", "default_load_kw": "0.6", "soc_drift_pct": "10",
		} {
			f.Set(k, v)
		}
		if v != "" {
			f.Set("pv_forecast", v)
		}
		return f
	}
	saved := DefaultSettings()
	saved.PVForecast = "p10"
	st, err := FromForm(form("p90"), saved)
	if err != nil || st.PVForecast != "p90" {
		t.Fatalf("p90: got %q, %v", st.PVForecast, err)
	}
	// A form without the field keeps the saved choice.
	if st, err = FromForm(form(""), saved); err != nil || st.PVForecast != "p10" {
		t.Fatalf("absent: got %q, %v, want the saved p10", st.PVForecast, err)
	}
	if _, err = FromForm(form("p75"), saved); err == nil {
		t.Fatal("p75 was accepted")
	}
}
