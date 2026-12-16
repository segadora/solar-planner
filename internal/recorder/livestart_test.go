package recorder

import (
	"testing"
	"time"
)

// live_start is the first timestamp the recorder ever wrote for a metric, so a
// later flush never moves it.
func TestLiveStartIsWriteOnce(t *testing.T) {
	st := openStore(t)
	w := NewWriter(st, "test", t0)
	w.Add(Reading{At: t0, Values: map[string]float64{MetricPV: 1}})
	flush(t, w, t0, true)

	w2 := NewWriter(st, "test", t0)
	w2.Add(Reading{At: t0.Add(2 * time.Hour), Values: map[string]float64{MetricPV: 2}})
	flush(t, w2, t0.Add(2*time.Hour), true)

	id, _, err := st.lookupMetric(MetricPV)
	if err != nil {
		t.Fatal(err)
	}
	var ts int64
	if err := st.db.QueryRow(`SELECT ts_ms FROM live_start WHERE metric_id = $1`, id).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	if ts != t0.UnixMilli() {
		t.Fatalf("live_start moved to %d, want the first sample %d", ts, t0.UnixMilli())
	}
}
