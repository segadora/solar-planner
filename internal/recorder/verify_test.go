package recorder

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// A store with archived hours and fresh samples reads as one continuous series.
func TestVerifyContinuous(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 4) // 12:00-15:59, a row a minute
	now := t0.Add(4*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil { // hours 12, 13, 14 archived (limit 15:30-1h)
		t.Fatal(err)
	}
	if _, err := st.Prune(now.AddDate(0, 0, 30), Retention{RecentDays: 1}); err != nil {
		t.Fatal(err)
	}
	checks, err := st.Verify(now, 6)
	if err != nil || len(checks) != 1 {
		t.Fatalf("%v, %v", checks, err)
	}
	c := checks[0]
	if c.Rows != 240 || c.Broken() || len(c.MissingHours) != 0 || !c.ArchivedTo.Equal(t0.Add(3*time.Hour)) || !c.Newest.Equal(t0.Add(4*time.Hour-time.Minute)) {
		t.Fatalf("check = %+v", c)
	}
	var out bytes.Buffer
	if err := VerifyReport(&out, checks, now, 6); err != nil || !strings.Contains(out.String(), "continuous") || !strings.Contains(out.String(), "rows     240") {
		t.Fatalf("report: %v\n%s", err, out.String())
	}
}

// A missing hour inside the archived range is reported; it is not an error.
func TestVerifyGap(t *testing.T) {
	st := openStore(t)
	writeHours(t, st, t0, 4)
	now := t0.Add(4*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM archive WHERE hour_ts = $1`, t0.Add(time.Hour).Unix()); err != nil { // the 13:00 hour
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DELETE FROM sample WHERE ts_ms >= $1 AND ts_ms < $2`, t0.Add(time.Hour).UnixMilli(), t0.Add(2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	checks, err := st.Verify(now, 6)
	if err != nil {
		t.Fatal(err)
	}
	c := checks[0]
	if len(c.MissingHours) != 1 || !c.MissingHours[0].Equal(t0.Add(time.Hour)) {
		t.Fatalf("missing hours = %v", c.MissingHours)
	}
	var out bytes.Buffer
	if err := VerifyReport(&out, checks, now, 6); err != nil || !strings.Contains(out.String(), "GAP: 1 hour(s)") {
		t.Fatalf("report: %v\n%s", err, out.String())
	}
}

// replaceBlob overwrites the archived hour of PV with an encoding of rows as
// given (the codec does not sort), claiming n rows.
func replaceBlob(t *testing.T, st *Store, hour time.Time, rows []Sample, n int) {
	t.Helper()
	id, ok, err := st.lookupMetric(MetricPV)
	if err != nil || !ok {
		t.Fatalf("metric: %v %v", ok, err)
	}
	blob, err := EncodeSamples(hour.UnixMilli(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE archive SET n = $1, data = $2 WHERE metric_id = $3 AND hour_ts = $4`, n, blob, id, hour.Unix()); err != nil {
		t.Fatal(err)
	}
}

func archivedStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	st := openStore(t)
	writeHours(t, st, t0, 4)
	now := t0.Add(4*time.Hour + 30*time.Minute)
	if _, err := st.Archive(now); err != nil {
		t.Fatal(err)
	}
	return st, now
}

// The ordering is checked on the source rows, through Store.Verify: an archive
// blob that really decodes out of order or with a repeat is a finding, though
// Samples would sort and de-duplicate it away.
func TestVerifyFlagsBackwardsAndDuplicates(t *testing.T) {
	ms := func(m int, v float64) Sample {
		return Sample{TS: t0.Add(time.Duration(m) * time.Minute).UnixMilli(), Value: v}
	}
	st, now := archivedStore(t)

	checks, err := st.Verify(now, 6)
	if err != nil || len(checks) != 1 || checks[0].Broken() {
		t.Fatalf("a healthy store is broken: %+v, %v", checks, err)
	}

	// Hour 12: 0, 2, 1, 1 minutes: one step back and one repeat.
	rows := []Sample{ms(0, 1), ms(2, 1), ms(1, 1), ms(1, 2)}
	replaceBlob(t, st, t0, rows, len(rows))
	if got, err := decodeBlob(st, t0); err != nil || len(got) != 4 || got[2].TS >= got[1].TS {
		t.Fatalf("the blob does not decode out of order: %v %v", got, err)
	}
	checks, err = st.Verify(now, 6)
	if err != nil {
		t.Fatal(err)
	}
	c := checks[0]
	if c.Backwards != 1 || c.Duplicates != 1 || !c.Broken() {
		t.Fatalf("check = %+v", c)
	}
	var out bytes.Buffer
	if err := VerifyReport(&out, checks, now, 6); err == nil || !strings.Contains(out.String(), "BROKEN") {
		t.Fatalf("a broken series did not fail the report: %v\n%s", err, out.String())
	}
	if _, err := openStore(t).Verify(t0, 0); err == nil {
		t.Error("0 hours accepted")
	}
}

// A blob whose n column disagrees with what it decodes to is a finding too.
func TestVerifyFlagsArchiveCountMismatch(t *testing.T) {
	st, now := archivedStore(t)
	rows, err := st.Samples(MetricPV, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	replaceBlob(t, st, t0, rows, len(rows)+3)
	checks, err := st.Verify(now, 6)
	if err != nil {
		t.Fatal(err)
	}
	if c := checks[0]; c.CountMismatch != 1 || !c.Broken() || c.Backwards != 0 {
		t.Fatalf("check = %+v", c)
	}
}

func TestCheckSeriesCounts(t *testing.T) {
	ms := func(m int) Sample { return Sample{TS: t0.Add(time.Duration(m) * time.Minute).UnixMilli()} }
	if c := checkSeries("a", []Sample{ms(0), ms(1), ms(2)}, time.Time{}); c.Broken() {
		t.Fatalf("ascending series flagged: %+v", c)
	}
	if c := checkSeries("b", []Sample{ms(0), ms(2), ms(1), ms(1)}, time.Time{}); c.Backwards != 1 || c.Duplicates != 1 {
		t.Fatalf("bad series = %+v", c)
	}
}

func decodeBlob(st *Store, hour time.Time) ([]Sample, error) {
	var codec string
	var data []byte
	if err := st.db.QueryRow(`SELECT codec, data FROM archive WHERE hour_ts = $1`, hour.Unix()).Scan(&codec, &data); err != nil {
		return nil, err
	}
	return DecodeSamples(codec, hour.UnixMilli(), data)
}
