package app

import (
	"testing"
	"time"

	"solar-planner/internal/planner"
	"solar-planner/internal/solar"
)

func recordedSpans(t *testing.T, a *App) []planner.ModeSpan {
	t.Helper()
	out, err := a.Planner.Store().ModeHistory(testNow.Add(-time.Hour), testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A guard hold through ApplyMode is recorded as a hold span with its source,
// and an apply with nothing to write extends the same span.
func TestApplyModeRecordsHoldSpan(t *testing.T) {
	inv := &fakeInv{vals: map[string]string{gridChargeTopic: "Enabled"}}
	a := lockTestApp(t)
	a.inv, a.sleep = inv, func(time.Duration) {}
	d := DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "guard"}
	if _, err := a.ApplyMode(d, testNow); err != nil {
		t.Fatal(err)
	}
	got := recordedSpans(t, a)
	if len(got) != 1 || got[0].Class != "hold" || got[0].Source != "guard" || got[0].Label != "Battery first · hold battery" {
		t.Fatalf("spans = %+v", got)
	}
	// A later apply extends the same span (no new row).
	if _, err := a.ApplyMode(d, testNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got = recordedSpans(t, a)
	if len(got) != 1 || !got[0].End.Equal(testNow.Add(2*time.Minute)) {
		t.Fatalf("span not extended: %+v", got)
	}
}

// A failed write records nothing, and the apply still reports the error.
func TestApplyModeFailedWriteRecordsNothing(t *testing.T) {
	inv := &fakeInv{fail: map[string]bool{gridChargeTopic: true}, vals: map[string]string{gridChargeTopic: "Enabled"}}
	a := lockTestApp(t)
	a.inv, a.sleep = inv, func(time.Duration) {}
	if _, err := a.ApplyMode(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow); err == nil {
		t.Fatal("expected the write error")
	}
	if got := recordedSpans(t, a); len(got) != 0 {
		t.Fatalf("recorded %+v after a failed write", got)
	}
}

// A dry apply only describes what would be written and records nothing.
func TestDryApplyRecordsNothing(t *testing.T) {
	inv := &fakeInv{vals: map[string]string{}}
	a := lockTestApp(t)
	a.inv, a.sleep = inv, func(time.Duration) {}
	if _, err := a.applyDesired(DesiredMode{Mode: planner.GridFirst, Source: "plan"}, testNow, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := recordedSpans(t, a); len(got) != 0 {
		t.Fatalf("recorded %+v on a dry run", got)
	}
	if len(inv.attempted) != 0 {
		t.Fatalf("dry run wrote %v", inv.attempted)
	}
	// The same decision applied for real is recorded.
	if _, err := a.applyDesired(DesiredMode{Mode: planner.GridFirst, Source: "plan"}, testNow, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := recordedSpans(t, a); len(got) != 1 || got[0].Class != "gridfirst" || got[0].Source != "plan" {
		t.Fatalf("spans = %+v", got)
	}
}

// noSOCInv reports neither the battery level nor the grid charge setting, so
// decideDesired degrades a hold to Load first.
type noSOCInv struct{ *fakeInv }

func (n noSOCInv) Status() (*solar.Status, error) {
	st, err := n.fakeInv.Status()
	if err != nil {
		return nil, err
	}
	st.SOCKnown = false
	delete(st.Values, gridChargeTopic)
	return st, nil
}

// The history records the decided mode, not the requested one: a hold that
// cannot be made safe runs as Load first and must be drawn as Load first.
func TestApplyModeRecordsDegradedMode(t *testing.T) {
	inv := noSOCInv{&fakeInv{vals: map[string]string{}}}
	a := lockTestApp(t)
	a.inv, a.sleep = inv, func(time.Duration) {}
	if _, err := a.ApplyMode(DesiredMode{Mode: planner.BatteryFirst, Hold: true, Source: "manual"}, testNow); err != nil {
		t.Fatal(err)
	}
	got := recordedSpans(t, a)
	if len(got) != 1 || got[0].Class != "loadfirst" || got[0].Mode != planner.LoadFirst.String() {
		t.Fatalf("spans = %+v, want the degraded Load first", got)
	}
}
