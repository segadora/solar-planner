package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"solar-planner/internal/recorder"
)

// A fresh install has no recording: the endpoint answers 200 with empty series,
// so every card can say "no data" instead of the page failing.
func TestInverterAPIWithoutARecording(t *testing.T) {
	a := openTestApp(t)
	rec := httptest.NewRecorder()
	inverterHandler(a).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter", nil))
	var d inverterData
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != 200 {
		t.Fatalf("no recording: %d %s (%v)", rec.Code, rec.Body, err)
	}
	if len(d.Series) != 0 || d.Hours != 24 {
		t.Fatalf("no recording: %+v", d)
	}
}

// The hours parameter is validated; anything but a positive number of hours
// within the retention scale is a 400.
func TestInverterAPIHours(t *testing.T) {
	a := openTestApp(t)
	h := inverterHandler(a)
	for _, bad := range []string{"abc", "0", "-1", "1e9"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter?hours="+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("hours=%s: %d, want 400", bad, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter", nil))
	var d inverterData
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != 200 || d.Hours != 24 {
		t.Fatalf("default hours: %d %s (%v)", rec.Code, rec.Body, err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter?hours=168", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != 200 || d.Hours != 168 {
		t.Fatalf("hours=168: %d %s (%v)", rec.Code, rec.Body, err)
	}
}

// With a recording the endpoint returns every requested topic: bucketed means
// with the topic's unit, and an absent series (not an error) for a topic the
// unit does not publish, so the card can say "no data".
func TestInverterAPISeries(t *testing.T) {
	a := openTestApp(t)
	st := a.Raw
	start := time.Now().Add(-2 * time.Hour).Truncate(time.Minute)
	w := recorder.NewWriter(st, "fake", start)
	for i := 0; i < 120; i++ { // two hours, one reading a minute
		at := start.Add(time.Duration(i) * time.Minute)
		w.Add(recorder.Reading{At: at, Values: map[string]float64{
			recorder.MetricPV: 1000 + float64(i), // as the Growatt source writes it

			"inverter_1/pv_voltage_1":   200 + float64(i%10),
			"inverter_1/grid_voltage":   230 + float64(i%5),
			"inverter_1/grid_voltage_2": 228 + float64(i%5),
			"inverter_1/grid_voltage_3": 231 + float64(i%5),
		}})
	}
	if err := w.Flush(start.Add(2*time.Hour), true); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	inverterHandler(a).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inverter?hours=3", nil))
	var d inverterData
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != 200 {
		t.Fatalf("with data: %d %s (%v)", rec.Code, rec.Body, err)
	}
	if d.From.After(d.To) || d.To.Before(start) {
		t.Fatalf("window = %s..%s, recording started %s", d.From, d.To, start)
	}
	pv := d.Series["total/pv_power"]
	if pv.Unit != "W" || len(pv.Points) == 0 {
		t.Fatalf("total/pv_power = %+v", pv)
	}
	for _, p := range pv.Points {
		if p.V < 1000 || p.V > 1120 {
			t.Errorf("pv point %d: v = %f, want 1000..1120", p.T, p.V)
		}
	}
	if v := d.Series["inverter_1/pv_voltage_1"]; v.Unit != "V" || len(v.Points) == 0 {
		t.Fatalf("inverter_1/pv_voltage_1 = %+v", v)
	}
	// The per-phase grid voltages the new cards read.
	for _, topic := range []string{"inverter_1/grid_voltage", "inverter_1/grid_voltage_2", "inverter_1/grid_voltage_3"} {
		if v := d.Series[topic]; v.Unit != "V" || len(v.Points) == 0 {
			t.Fatalf("%s = %+v", topic, v)
		}
	}
	// Nothing recorded for it in the window: an empty series, and the page
	// renders "no data".
	if s, ok := d.Series["total/battery_current"]; ok && len(s.Points) > 0 {
		t.Fatalf("battery_current = %+v, want absent or empty", s)
	}
	// Every topic the page asks for is present in the response (some empty).
	for _, topic := range inverterTopics {
		if _, ok := d.Series[topic]; !ok {
			t.Errorf("topic %s missing from the response", topic)
		}
	}
}
