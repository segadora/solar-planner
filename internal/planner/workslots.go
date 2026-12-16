package planner

import "time"

// WorkSlot is the inverter work mode slot the plan fills: a mode over a
// window of the day, "HH:MM"–"HH:MM" with the end minute included (the
// inverter's own convention, e.g. 02:00–04:59 for 02:00 to 05:00).
type WorkSlot struct {
	Mode       Mode
	Start, End string
}

// CurrentWorkSlot is the window control puts into work mode slot 1: the
// stretch of the plan's mode running now, from where that run starts to
// where it ends, cut at midnight on either side (the inverter takes no
// window across midnight). Charging and holding share a Battery first
// stretch; the inverter-wide charge settings tell them apart. Load first is
// no slot (the inverter's default): ok is false then, and when the plan
// doesn't cover now.
//
// An active override is laid over the plan as Render does. followPlan false
// leaves the plan's own periods out (automatic control is off), so only the
// override's are left.
func CurrentWorkSlot(doc *Doc, ov *Override, followPlan bool, now time.Time) (ws WorkSlot, ok bool) {
	if doc == nil || len(doc.Slots) == 0 || len(doc.Modes) != len(doc.Slots) {
		return WorkSlot{}, false
	}
	n := len(doc.Slots)
	modes := make([]Mode, n)
	if followPlan {
		copy(modes, doc.Modes)
	}
	if ov != nil && ov.Active(now) {
		rates, stops, sources := make([]float64, n), make([]float64, n), make([]string, n)
		modes, _, _, _ = overrideModes(doc.Settings, doc.Slots, ov, modes, rates, stops, sources)
	}

	cur := -1
	for i, sl := range doc.Slots {
		if !now.Before(sl.Start) && now.Before(sl.End) {
			cur = i
			break
		}
	}
	if cur < 0 || modes[cur] == LoadFirst {
		return WorkSlot{}, false
	}
	m := modes[cur]
	first, last := cur, cur
	for first > 0 && modes[first-1] == m && doc.Slots[first-1].End.Equal(doc.Slots[first].Start) {
		first--
	}
	for last < n-1 && modes[last+1] == m && doc.Slots[last+1].Start.Equal(doc.Slots[last].End) {
		last++
	}

	y, mo, d := now.Date()
	dayStart := time.Date(y, mo, d, 0, 0, 0, 0, now.Location())
	dayEnd := time.Date(y, mo, d+1, 0, 0, 0, 0, now.Location())
	s, e := doc.Slots[first].Start, doc.Slots[last].End
	if s.Before(dayStart) {
		s = dayStart
	}
	if e.After(dayEnd) {
		e = dayEnd
	}
	loc := now.Location()
	return WorkSlot{Mode: m,
		Start: s.In(loc).Format("15:04"),
		End:   e.Add(-time.Minute).In(loc).Format("15:04")}, true
}
