package recorder

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/dbtest"
	"solar-planner/internal/growatt"
)

// stubMeasure is a measurer returning a fixed snapshot, or an error after
// n successes (n < 0 = never fails).
type stubMeasure struct {
	sn    *growatt.Snapshot
	err   error
	calls int
}

func (s *stubMeasure) Measure(ctx context.Context) (*growatt.Snapshot, error) {
	s.calls++
	return s.sn, s.err
}

func growattSnapshot() *growatt.Snapshot {
	return &growatt.Snapshot{
		PVW: 3000, LoadW: 1500, GridW: -2000, BatteryW: 4000, SOCPct: 42,
		Vac1: 230.5, Vac2: 228.1, Vac3: 231.2,
		Vbat: 704, Ibat: -1.7, Fac: 49.98,
		Vpv1: 261.8, Ipv1: 0.2, Vpv2: 143.6, Ipv2: 0.3,
	}
}

func TestGrowattSourceEmits(t *testing.T) {
	cfg := growattConfig{Host: "unit:502", Unit: 1}
	meas := &stubMeasure{sn: growattSnapshot()}
	s := NewGrowattSource(func() (growattConfig, error) { return cfg, nil })
	s.device = func(growattConfig) (measurer, error) { return meas, nil }
	s.emitEvery, s.configEvery = 5*time.Millisecond, time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var readings []Reading
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, func(r Reading) { readings = append(readings, r) }) }()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run: %v", err)
	}
	if len(readings) < 2 {
		t.Fatalf("no readings: %d", len(readings))
	}
	r := readings[0]
	if r.Values[MetricPV] != 3000 || r.Values[MetricLoad] != 1500 ||
		r.Values[MetricGrid] != -2000 || r.Values[MetricBattery] != 4000 || r.Values[MetricSOC] != 42 {
		t.Fatalf("values: %v", r.Values)
	}
	// The grid voltages are recorded under the topic names the pages read,
	// phase 1 as the topic the Solar Assistant history already uses.
	if r.Values["inverter_1/grid_voltage"] != 230.5 ||
		r.Values["inverter_1/grid_voltage_2"] != 228.1 ||
		r.Values["inverter_1/grid_voltage_3"] != 231.2 {
		t.Fatalf("grid voltages: %v", r.Values)
	}
	// The rest of what the reads give, under the topics the Inverter pages read.
	for topic, want := range map[string]float64{
		"total/battery_voltage": 704, "total/battery_current": -1.7, "inverter_1/grid_frequency": 49.98,
		"inverter_1/pv_voltage_1": 261.8, "inverter_1/pv_current_1": 0.2,
		"inverter_1/pv_voltage_2": 143.6, "inverter_1/pv_current_2": 0.3,
	} {
		if got, ok := r.Values[topic]; !ok || got != want {
			t.Errorf("%s = %v (%v), want %v", topic, got, ok, want)
		}
	}
}

func TestGrowattSourceFailsOnMeasureError(t *testing.T) {
	cfg := growattConfig{Host: "unit:502", Unit: 1}
	meas := &stubMeasure{err: errors.New("modbus timeout")}
	s := NewGrowattSource(func() (growattConfig, error) { return cfg, nil })
	s.device = func(growattConfig) (measurer, error) { return meas, nil }
	s.emitEvery, s.configEvery = 5*time.Millisecond, time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := make(chan error, 1)
	go func() { err <- s.Run(ctx, func(Reading) {}) }()
	if got := <-err; got == nil || got.Error() != "modbus timeout" {
		t.Fatalf("error: %v", got)
	}
}

func TestGrowattSourceWaitsForConfig(t *testing.T) {
	// An empty host waits instead of failing, until one is configured.
	var host atomic.Value // string
	host.Store("")
	s := NewGrowattSource(func() (growattConfig, error) {
		return growattConfig{Host: host.Load().(string)}, nil
	})
	s.device = func(c growattConfig) (measurer, error) {
		meas := &stubMeasure{sn: growattSnapshot()}
		return meas, nil
	}
	s.emitEvery, s.configEvery = 5*time.Millisecond, 10*time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var readings []Reading
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, func(r Reading) { readings = append(readings, r) }) }()
	time.Sleep(60 * time.Millisecond)
	host.Store("unit:502") // "entered" under Connections mid-run
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run: %v", err)
	}
	if len(readings) == 0 {
		t.Fatal("no readings after the host was entered")
	}
}

func credStore(t *testing.T, c appconfig.Credentials) (*sql.DB, *appconfig.Store) {
	t.Helper()
	d := dbtest.New(t)
	st, err := appconfig.NewStore(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	return d, st
}

// The source reads its connection from the saved settings.
func TestGrowattSourceReadsTheSavedConnection(t *testing.T) {
	d, _ := credStore(t, appconfig.Credentials{GrowattHost: "gw:502", GrowattUnit: 2})
	cfg, err := growattConfigFunc(d)()
	if err != nil || cfg != (growattConfig{Host: "gw:502", Unit: 2}) {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	meas := &stubMeasure{sn: growattSnapshot()}
	s := NewGrowattSource(growattConfigFunc(d))
	s.device = func(growattConfig) (measurer, error) { return meas, nil }
	s.emitEvery, s.configEvery = 5*time.Millisecond, time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	var readings []Reading
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, func(r Reading) { readings = append(readings, r) }) }()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("growatt run: %v", err)
	}
	if len(readings) == 0 {
		t.Fatal("no readings from the growatt source")
	}
}

func TestGrowattSourceNoticesAChangedConnection(t *testing.T) {
	// A changed serial server address ends the session with
	// ErrCredentialsChanged, so the recorder reconnects to the new one.
	d2, st := credStore(t, appconfig.Credentials{GrowattHost: "gw:502"})
	_ = d2
	s := NewGrowattSource(growattConfigFunc(d2))
	s.emitEvery, s.configEvery = 5*time.Millisecond, 10*time.Millisecond
	s.device = func(growattConfig) (measurer, error) { return &stubMeasure{sn: growattSnapshot()}, nil }

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, func(Reading) {}) }()
	time.Sleep(30 * time.Millisecond)
	if err := st.Save(appconfig.Credentials{GrowattHost: "other:502"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrCredentialsChanged) {
			t.Fatalf("config change: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("config change not noticed")
	}
}
