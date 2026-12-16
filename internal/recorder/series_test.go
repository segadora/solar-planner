package recorder

import (
	"testing"
	"time"
)

// TopicSeries buckets any recorded topic's minute roll-ups; History stays
// strict for the planner, this one serves graphs.
func TestTopicSeries(t *testing.T) {
	st := openStore(t)
	// Ten minutes of a rising value at the source's 1 Hz, starting on a
	// 5-minute boundary so the buckets are exact.
	start := time.Unix(1_700_000_100, 0).UTC()
	w := NewWriter(st, "fake", start)
	for i := 0; i < 600; i++ {
		w.Add(Reading{At: start.Add(time.Duration(i) * time.Second),
			Values: map[string]float64{"inverter_1/pv_voltage_1": float64(i)}})
	}
	if err := w.Flush(start.Add(10*time.Minute), true); err != nil {
		t.Fatal(err)
	}

	ro := New(st.db) // a reader's own Store, as the web process has
	to := start.Add(10 * time.Minute)
	pts, err := ro.TopicSeries("inverter_1/pv_voltage_1", start, to, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 {
		t.Fatalf("got %d buckets, want 2 (%+v)", len(pts), pts)
	}
	for i, p := range pts {
		if p.Start.Unix()%(5*60) != 0 {
			t.Errorf("bucket %d starts at %s, not on a 5-minute boundary", i, p.Start)
		}
	}
	if m := pts[0].Mean; m < 149 || m > 150 {
		t.Errorf("first bucket mean = %f, want about 149.5", m)
	}
	if m := pts[1].Mean; m < 449 || m > 450 {
		t.Errorf("second bucket mean = %f, want about 449.5", m)
	}

	// A window that starts inside a bucket still plots that bucket, over the
	// minutes it covers (the query cannot blank the newest data just because
	// the window began mid-bucket). mid = 22:19:10, so the first bucket only
	// holds the 22:19 roll-up: values 240–299.
	mid := start.Add(250 * time.Second)
	pts, err = ro.TopicSeries("inverter_1/pv_voltage_1", mid, to, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 || !pts[0].Start.Equal(start) || pts[0].Mean < 269 || pts[0].Mean > 270 || pts[1].Mean < 449 || pts[1].Mean > 450 {
		t.Fatalf("mid-window query gave %+v, want the partial first bucket (269.5) and the full second (449.5)", pts)
	}

	// A hole in the recording is a hole between buckets, not a flat line.
	pts, err = ro.TopicSeries("inverter_1/pv_voltage_1", to, to.Add(10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 0 {
		t.Fatalf("empty window gave %+v, want no points", pts)
	}

	// A topic the recorder never wrote is an empty series, not an error.
	pts, err = ro.TopicSeries("inverter_1/ac_output_voltage", start, to, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 0 {
		t.Fatalf("unknown topic gave %+v, want no points", pts)
	}

	// A step below a minute is a programming error, not a query.
	if _, err := ro.TopicSeries("inverter_1/pv_voltage_1", start, to, 30*time.Second); err == nil {
		t.Fatal("30 s step was accepted")
	}
}

// A topic with a canonical metric (the power lines and the battery level)
// reads the canonical rows: the Growatt source writes only those, so the
// topic name has no rows since the SolarAssistant source went.
func TestTopicSeriesCanonical(t *testing.T) {
	st := openStore(t)
	start := time.Unix(1_700_000_100, 0).UTC()
	w := NewWriter(st, "growatt", start)
	for i := 0; i < 300; i++ {
		w.Add(Reading{At: start.Add(time.Duration(i) * time.Second),
			Values: map[string]float64{MetricPV: 2000}})
	}
	if err := w.Flush(start.Add(5*time.Minute), true); err != nil {
		t.Fatal(err)
	}
	pts, err := New(st.db).TopicSeries("total/pv_power", start, start.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 || pts[0].Mean != 2000 {
		t.Fatalf("total/pv_power gave %+v, want one 2000 W bucket from %s", pts, MetricPV)
	}
}
