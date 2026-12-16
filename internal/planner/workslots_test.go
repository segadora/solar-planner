package planner

import (
	"testing"
	"time"
)

// workDoc is a plan of half hours from start with the given modes.
func workDoc(start time.Time, modes ...Mode) *Doc {
	d := &Doc{Settings: DefaultSettings(), Start: start}
	for i, m := range modes {
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		d.Slots = append(d.Slots, Slot{Start: s, End: s.Add(30 * time.Minute), Hours: 0.5})
		d.Modes = append(d.Modes, m)
		d.Rates = append(d.Rates, 0)
		d.Stops = append(d.Stops, 0)
	}
	d.End = d.Slots[len(d.Slots)-1].End
	return d
}

func TestCurrentWorkSlot(t *testing.T) {
	L, B, G := LoadFirst, BatteryFirst, GridFirst
	// 22:00 – 02:00 across midnight.
	start := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
	doc := workDoc(start, B, B, L, G, B, B, L, B)

	for _, tc := range []struct {
		name string
		at   time.Duration // after start
		want WorkSlot
		ok   bool
	}{
		{"the stretch running now, to its end", 10 * time.Minute, WorkSlot{B, "22:00", "22:59"}, true},
		{"later in the same stretch: the same window", 40 * time.Minute, WorkSlot{B, "22:00", "22:59"}, true},
		{"Load first has no slot", 65 * time.Minute, WorkSlot{}, false},
		{"a stretch crossing midnight is cut there", 95 * time.Minute, WorkSlot{G, "23:30", "23:59"}, true},
		{"after midnight it starts at 00:00", 125 * time.Minute, WorkSlot{B, "00:00", "00:59"}, true},
		{"the last one", 215 * time.Minute, WorkSlot{B, "01:30", "01:59"}, true},
		{"past the plan", 5 * time.Hour, WorkSlot{}, false},
	} {
		got, ok := CurrentWorkSlot(doc, nil, true, start.Add(tc.at))
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got %+v %v, want %+v %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	// A plan rebuilt mid-half-hour starts its first slot then.
	mid := start.Add(7 * time.Minute)
	late := workDoc(mid, B, L)
	if got, ok := CurrentWorkSlot(late, nil, true, mid.Add(time.Minute)); !ok || got != (WorkSlot{B, "22:07", "22:36"}) {
		t.Errorf("rebuilt plan: %+v %v", got, ok)
	}
}

func TestCurrentWorkSlotOverride(t *testing.T) {
	L, B, G := LoadFirst, BatteryFirst, GridFirst
	start := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
	doc := workDoc(start, B, B, L, G)
	ov := &Override{Kind: "manual", Mode: "grid_first", Until: start.Add(time.Hour), CreatedAt: start}

	// Without automatic control only an override's periods are left.
	if got, ok := CurrentWorkSlot(doc, nil, false, start); ok {
		t.Fatalf("not following the plan = %+v, want none", got)
	}
	if got, ok := CurrentWorkSlot(doc, ov, false, start); !ok || got != (WorkSlot{G, "22:00", "22:59"}) {
		t.Fatalf("override only = %+v %v", got, ok)
	}
	// Laid over the plan, the override's Grid first is its own stretch.
	if got, ok := CurrentWorkSlot(doc, ov, true, start.Add(10*time.Minute)); !ok || got != (WorkSlot{G, "22:00", "22:59"}) {
		t.Fatalf("override over the plan = %+v %v", got, ok)
	}
	if got, ok := CurrentWorkSlot(nil, nil, true, start); ok {
		t.Fatalf("no plan = %+v", got)
	}
}
