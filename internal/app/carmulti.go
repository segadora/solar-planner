package app

// Several cars, each on its own charger: once any car has a charger assigned
// (Settings → Car), the plan and the charger control work per car, and only one
// car charges at a time. Without an assignment the single default car is
// charged on whatever charger it is plugged into (car.go).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"solar-planner/internal/charger"
	"solar-planner/internal/planner"
)

// startGrace is how long a car the app started may take to draw power before
// it loses its turn; idleSkip is how long it is then passed over.
const (
	startGrace = 3 * time.Minute
	idleSkip   = 30 * time.Minute
)

// assignedCars are the cars with a charger of their own; none means the
// single-car behaviour. If they can't be read, the last known ones stand: the
// single-car control would command any charger.
func (a *App) assignedCars() []Car {
	if a.DB == nil {
		return nil
	}
	cars, err := a.Cars()
	carMu.Lock()
	defer carMu.Unlock()
	if err != nil {
		log.Printf("car: %v", err)
		return slices.Clone(a.Car.assigned)
	}
	a.Car.assigned = slices.DeleteFunc(cars, func(c Car) bool { return c.ChargerID == "" })
	return slices.Clone(a.Car.assigned)
}

// plannable are the cars the app charges: with a charger and a battery size.
// The one that must be ready first comes first, as the plan orders them.
func plannable(cars []Car, now time.Time) []Car {
	out := slices.DeleteFunc(slices.Clone(cars), func(c Car) bool { return c.CapacityKWh <= 0 })
	deadline := func(c Car) (time.Time, bool) {
		return planner.Settings{CarReadyBy: c.ReadyBy}.CarDeadline(now)
	}
	slices.SortStableFunc(out, func(x, y Car) int {
		dx, okx := deadline(x)
		dy, oky := deadline(y)
		switch {
		case okx && !oky:
			return -1
		case !okx && oky:
			return 1
		case okx && !dx.Equal(dy):
			return dx.Compare(dy)
		}
		return x.ID - y.ID
	})
	return out
}

func chargersByID(cs []charger.Charger) map[string]charger.Charger {
	m := make(map[string]charger.Charger, len(cs))
	for _, c := range cs {
		m[c.ID] = c
	}
	return m
}

func paused(c charger.Charger) bool { return c.Paused != nil && *c.Paused }

// ---- the chargers, here and in the other processes ----

// chargerSnapshot is the chargers as the car loop last read them.
type chargerSnapshot struct {
	cs      []charger.Charger
	done    map[string]bool // see carState.done
	session string          // the charger running the app's own charge
	manual  bool            // the start button asked for it
	held    map[string]bool // see carState.held
}

// seenChargers is the car loop's snapshot. The jobs read what the web server
// stored, and get nothing once that is old.
func (a *App) seenChargers(now time.Time) chargerSnapshot {
	carMu.Lock()
	if a.Car.loop || a.ReadOnly {
		defer carMu.Unlock()
		return chargerSnapshot{cs: slices.Clone(a.Car.Chargers), done: maps.Clone(a.Car.done), session: a.Car.session}
	}
	carMu.Unlock()
	return a.storedChargers(now.Add(-carStateMaxAge))
}

func (a *App) storedChargers(since time.Time) chargerSnapshot {
	s := chargerSnapshot{done: map[string]bool{}, held: map[string]bool{}}
	if a.DB == nil {
		return s
	}
	rows, err := a.DB.Query(`SELECT charger_id, mode, paused, done, session, manual, held FROM charger_state WHERE updated > $1 ORDER BY charger_id`, since.UnixMilli())
	if err != nil {
		log.Printf("chargers: %v", err)
		return s
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c charger.Charger
		var done, session, manual, held bool
		if err := rows.Scan(&c.ID, &c.OperatingMode, &c.Paused, &done, &session, &manual, &held); err != nil {
			log.Printf("chargers: %v", err)
			break
		}
		s.cs = append(s.cs, c)
		if done {
			s.done[c.ID] = true
		}
		if held {
			s.held[c.ID] = true
		}
		if session {
			s.session, s.manual = c.ID, manual
		}
	}
	return s
}

// saveChargerState stores the chargers for the other processes, and so that
// "done" and the session survive a restart. Only the process running the car
// loop writes.
func (a *App) saveChargerState(now time.Time) {
	carMu.Lock()
	loop := a.Car.loop
	cs, done, session, manual := slices.Clone(a.Car.Chargers), maps.Clone(a.Car.done), a.Car.session, a.Car.manual
	held := maps.Clone(a.Car.held)
	carMu.Unlock()
	if !loop || a.DB == nil {
		return
	}
	for _, c := range cs {
		if _, err := a.DB.Exec(`INSERT INTO charger_state (charger_id, mode, paused, done, session, manual, updated, held)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (charger_id) DO UPDATE SET mode = EXCLUDED.mode, paused = EXCLUDED.paused,
				done = EXCLUDED.done, session = EXCLUDED.session, manual = EXCLUDED.manual, updated = EXCLUDED.updated, held = EXCLUDED.held`,
			c.ID, c.OperatingMode, c.Paused, done[c.ID], c.ID == session, c.ID == session && manual, now.UnixMilli(), held[c.ID]); err != nil {
			log.Printf("chargers: %v", err)
		}
	}
}

// carDrawKW is what the charging cars draw together, for the fuse limit.
func (a *App) carDrawKW(set planner.Settings) float64 {
	cars := a.assignedCars()
	if len(cars) == 0 {
		return set.CarDrawKW()
	}
	sum := 0.0
	for _, ch := range a.seenChargers(time.Now()).cs {
		if !ch.Charging() {
			continue
		}
		kw := set.CarDrawKW() // a charger without a car: assume the usual one
		for _, c := range cars {
			if c.ChargerID == ch.ID && c.MaxKW > 0 {
				kw = c.MaxKW
			}
		}
		sum += kw
	}
	if sum <= 0 {
		return set.CarDrawKW()
	}
	return sum
}

// ---- planning ----

// carPlanInputs is the cars' part of the plan inputs: one per car with its own
// charger, or the single car.
func (a *App) carPlanInputs() []planner.CarInput {
	if a.settings().CarMode == planner.CarModeSurplus {
		return nil // the car takes surplus, nothing the plan could place
	}
	cars := a.assignedCars()
	if len(cars) == 0 {
		return []planner.CarInput{a.carPlanInput()}
	}
	if !a.carConfigured() {
		return nil
	}
	now := time.Now().In(a.Location)
	seen := a.seenChargers(now)
	byID := chargersByID(seen.cs)
	planned := plannable(cars, now)
	ahead := a.storedPlanCars(now)
	var out []planner.CarInput
	managed := map[string]bool{}
	for _, c := range planned {
		managed[c.ChargerID] = true
		ch, ok := byID[c.ChargerID]
		in := planner.CarInput{ID: c.ID, Name: c.Name, CapacityKWh: c.CapacityKWh, MaxKW: c.MaxKW, ReadyBy: c.ReadyBy,
			TargetSOC: planner.CarTargetSOC(c.MaxSOC)}
		// Running, for the plan, is the app's own charge or one it can't
		// stop: a car that started by itself still goes in the cheap hours.
		in.Charging = ok && ch.Charging() && (c.ChargerID == seen.session || ch.Paused == nil)
		// A car that stopped by itself can't be started again; one that
		// never reports is also done once it has had its time.
		full := ch.OperatingMode == charger.ModeFinished && !paused(ch)
		in.Plugged = ok && ch.Connected() && !full && !seen.done[c.ChargerID]
		switch {
		case c.SeenAt == nil:
			in.SOCKnown, in.Assumed = true, true // assumed empty
		// A car that stopped reporting keeps the charging already
		// planned, from its last level.
		case c.SOC != nil && (c.Fresh(now) || ahead[c.ID]):
			in.SOC, in.SOCKnown = *c.SOC, true
		}
		out = append(out, in)
	}
	for _, ch := range seen.cs {
		if ch.Charging() && !managed[ch.ID] {
			name := a.chargerLabel(ch)
			out = append(out, planner.CarInput{External: true, Name: name, Plugged: true, Charging: true})
		}
	}
	return out
}

// chargerLabel is the charger's name, looked up when the reading has none (the
// stored state keeps only what the control needs).
func (a *App) chargerLabel(ch charger.Charger) string {
	if ch.Name == "" && a.DB != nil {
		_ = a.DB.QueryRow(`SELECT name FROM chargers WHERE id = $1`, ch.ID).Scan(&ch.Name)
	}
	return chargerName(ch)
}

// restoreCar takes over from the previous web server, with several cars: a
// car that is done stays done, and a charge it was running (charging says one
// was) is still the app's. With a single car nothing is restored, except in
// surplus mode (restoreSurplus).
func (a *App) restoreCar(charging bool) {
	if a.settings().CarMode == planner.CarModeSurplus {
		a.restoreSurplus(time.Now())
		return
	}
	if len(a.assignedCars()) == 0 {
		return
	}
	stored := a.storedChargers(time.Time{})
	if !charging {
		stored.session, stored.manual = "", false
	}
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.done = stored.done
	a.Car.session, a.Car.manual, a.Car.sessionCharged = stored.session, stored.manual, stored.session != ""
}

// storedPlanCars is the cars the stored plan still charges. It reads the plan
// as saved: the inputs of a new one are built from it.
func (a *App) storedPlanCars(now time.Time) map[int]bool {
	ahead := map[int]bool{}
	if a.Planner == nil {
		return ahead
	}
	doc, err := a.Planner.Store().PlanDoc()
	if err != nil || doc == nil {
		return ahead
	}
	for _, s := range doc.Slots {
		if s.CarKW > 0 && s.End.After(now) {
			ahead[s.CarID] = true
		}
	}
	return ahead
}

// carWindowsEnded marks a car that never reports as done when the window the
// plan gave it is over: it has had the time a full charge takes. This must run
// before a replan, which would otherwise find it still "empty".
func (a *App) carWindowsEnded(assigned []Car, set planner.Settings, now time.Time) {
	current, ahead := a.plannedCars(now)
	carMu.Lock()
	defer carMu.Unlock()
	if a.Car.session == "" || a.Car.manual || set.CarMode == "now" || !a.Car.sessionCharged {
		return
	}
	for _, c := range assigned {
		if c.ChargerID == a.Car.session && c.SeenAt == nil && current != c.ID && !ahead[c.ID] {
			if a.Car.done == nil {
				a.Car.done = map[string]bool{}
			}
			a.Car.done[c.ChargerID] = true
		}
	}
}

// plannedCars is the car the plan's running half hour charges (0 = none), and
// the cars with charging from now on.
func (a *App) plannedCars(now time.Time) (current int, ahead map[int]bool) {
	ahead = map[int]bool{}
	if a.Planner == nil {
		return 0, ahead
	}
	p, err := a.CurrentPlan()
	if err != nil {
		return 0, ahead
	}
	for _, s := range p.Slots {
		if s.CarKW <= 0 || !s.End.After(now) {
			continue
		}
		ahead[s.CarID] = true
		if s.Current {
			current = s.CarID
		}
	}
	return current, ahead
}

// carReplanSeveral rebuilds the plan when the cars it charges are not the cars
// that need it (see carReplan).
func (a *App) carReplanSeveral(set planner.Settings, now time.Time) {
	_, ahead := a.plannedCars(now)
	want := map[int]bool{}
	for _, in := range a.carPlanInputs() {
		if in.External {
			continue
		}
		cs := set
		cs.CarCapacityKWh = in.CapacityKWh
		if need, ok := cs.CarNeed(in); ok && need > 0.05 {
			want[in.ID] = true
		}
	}
	var differ []string
	for id := range want {
		if !ahead[id] {
			differ = append(differ, fmt.Sprintf("+%d", id))
		}
	}
	for id := range ahead {
		if !want[id] {
			differ = append(differ, fmt.Sprintf("-%d", id))
		}
	}
	if len(differ) == 0 {
		return
	}
	slices.Sort(differ)
	a.replanFor("cars "+strings.Join(differ, " "), "the cars that need charging changed", now)
}

// ---- control ----

// carControlSeveral runs the chargers' sessions, once per check:
//
//   - at most one car charges. The plan's current half hour says which; in
//     "now" mode they go one after another, the one to be ready first first;
//   - a second car that starts by itself is paused until its turn;
//   - a charger without a car is never commanded, and while anything charges
//     no other car is started;
//   - a car that was started but doesn't draw within startGrace loses its
//     turn for a while;
//   - the start button's session runs until it is stopped, unplugged or the
//     car stops by itself.
//
// The caller holds carCheckMu, as the buttons do.
func (a *App) carControlSeveral(ctx context.Context, cs []charger.Charger, assigned []Car, set planner.Settings, now time.Time) {
	cars := plannable(assigned, now)
	byID := chargersByID(cs)
	byCharger := map[string]Car{}
	for _, c := range cars {
		byCharger[c.ChargerID] = c
	}
	current, ahead := a.plannedCars(now)
	nowMode := set.CarMode == "now"

	carMu.Lock()
	if a.Car.held == nil {
		a.Car.held = map[string]bool{}
	}
	if a.Car.done == nil {
		a.Car.done = map[string]bool{}
	}
	for _, ch := range cs {
		if !ch.Connected() {
			delete(a.Car.held, ch.ID)
			delete(a.Car.done, ch.ID)
			delete(a.Car.idle, ch.ID)
		}
	}
	for id := range a.Car.held {
		if !nowMode && byCharger[id].ID != current {
			delete(a.Car.held, id) // the stop button held its window; it is over
		}
	}
	session, manual := a.Car.session, a.Car.manual
	if session == "" {
		a.Car.sessionCharged = false
	}
	if s, ok := byID[session]; ok && s.Charging() {
		a.Car.sessionCharged = true
	}
	charged, startedAt := a.Car.sessionCharged, a.Car.sessionAt
	held, done := maps.Clone(a.Car.held), maps.Clone(a.Car.done)
	idle := map[string]bool{}
	for id, until := range a.Car.idle {
		idle[id] = now.Before(until)
	}
	carMu.Unlock()
	// A started car may take a moment to draw, and to say so.
	pending := !charged && now.Sub(startedAt) < startGrace

	setSession := func(id string, man bool) {
		a.setCarSession(id, man, now)
		session, manual, charged = id, man, false
		startedAt, pending = now, id != ""
	}
	setDone := func(id string) {
		carMu.Lock()
		a.Car.done[id] = true
		carMu.Unlock()
		done[id] = true
	}
	wanted := func(c Car) bool {
		return !held[c.ChargerID] && !done[c.ChargerID] && !idle[c.ChargerID] && (nowMode || current == c.ID)
	}

	// The session ends by itself when its car stops drawing without a pause.
	if session != "" {
		s, ok := byID[session]
		c, mine := byCharger[session]
		switch {
		case !ok || !mine || !s.Connected():
			setSession("", false)
		case charged && !s.Charging() && !paused(s):
			if c.SeenAt == nil {
				setDone(session) // full: the only way to know for this car
			}
			setSession("", false)
		}
	}

	// Which charge stays, when something charges that isn't ours.
	keeper := session
	if keeper == "" {
		for _, ch := range cs { // one that can't be stopped
			if _, mine := byCharger[ch.ID]; ch.Charging() && (!mine || ch.Paused == nil) {
				keeper = ch.ID
				break
			}
		}
		for _, c := range cars { // else the one whose turn it is
			if keeper == "" && byID[c.ChargerID].Charging() && wanted(c) {
				keeper = c.ChargerID
			}
		}
		for _, c := range cars {
			if keeper == "" && byID[c.ChargerID].Charging() {
				keeper = c.ChargerID
			}
		}
	}

	pause := func(ch charger.Charger, c Car, why string) bool {
		if !a.chargerCommand(ctx, ch, charger.Pause, now) {
			return false
		}
		a.LogEvent("car", "charger", "pause", fmt.Sprintf("%s: charging paused on %s — %s", c.Name, chargerName(ch), why), nil)
		return true
	}
	for _, c := range cars {
		ch, ok := byID[c.ChargerID]
		if !ok || !ch.Charging() {
			continue
		}
		switch {
		case ch.ID == session:
			why := ""
			switch {
			case manual || nowMode:
			case held[ch.ID]:
				why = "the stop button was pressed"
			case current != c.ID:
				why = "its planned charging window is over"
			}
			if why != "" && pause(ch, c, why) {
				setSession("", false)
				if c.SeenAt == nil && !ahead[c.ID] {
					setDone(ch.ID) // it has had the time a full charge takes
				}
				a.carResume(now)
			}
		case ch.ID != keeper:
			if ch.Paused != nil {
				pause(ch, c, "another car is charging; it gets its turn")
			}
		case wanted(c):
			setSession(ch.ID, false) // it is its turn: the app's own from now
		case !held[ch.ID] && ahead[c.ID] && ch.Paused != nil &&
			(c.SeenAt == nil || c.Fresh(now) && c.SOC != nil && *c.SOC < planner.CarTargetSOC(c.MaxSOC)):
			pause(ch, c, "the plan will charge it in the cheapest hours")
		}
	}

	// Start the next one, once nothing charges.
	if slices.ContainsFunc(cs, charger.Charger.Charging) {
		return
	}
	candidates := cars
	if c, ok := byCharger[session]; ok {
		ch := byID[session]
		switch {
		case !charged && !pending:
			// Started a while ago and never drew: full, or on a timer of
			// its own. Pause it so it can't start later beside another.
			if ch.Paused != nil {
				a.chargerCommand(ctx, ch, charger.Pause, now)
			}
			a.skipCharger(session, now.Add(idleSkip))
			idle[session] = true
			a.LogEvent("car", "charger", "idle", fmt.Sprintf("%s: not drawing power on %s; the next car gets its turn", c.Name, chargerName(ch)), nil)
			setSession("", false)
		case manual || wanted(c):
			candidates = []Car{c} // started, not drawing yet
		case pending:
			// Its turn is over before it started drawing: pause it first,
			// and start no other until that has worked.
			if pause(ch, c, "its planned charging window is over") {
				setSession("", false)
			}
			return
		default:
			setSession("", false)
		}
	}
	for _, c := range candidates {
		ch, ok := byID[c.ChargerID]
		own := session == c.ChargerID
		asked := own && manual || wanted(c)
		if !ok || !ch.Connected() || !canStart(ch) || !asked {
			continue
		}
		if a.chargerCommand(ctx, ch, charger.Resume, now) {
			man := own && manual
			if !own {
				setSession(ch.ID, man) // a retry keeps its start time
			}
			who := "the plan"
			if man {
				who = "the start button"
			}
			a.LogEvent("car", "charger", "start", fmt.Sprintf("%s: charging started on %s (%s)", c.Name, chargerName(ch), who), nil)
		}
		return
	}
}

// setCarSession records which charger runs the app's charge ("" = none).
func (a *App) setCarSession(id string, manual bool, now time.Time) {
	carMu.Lock()
	defer carMu.Unlock()
	a.Car.session, a.Car.manual, a.Car.sessionCharged, a.Car.sessionAt = id, manual, false, now
}

// skipCharger passes over a charger until then.
func (a *App) skipCharger(id string, until time.Time) {
	carMu.Lock()
	defer carMu.Unlock()
	if a.Car.idle == nil {
		a.Car.idle = map[string]time.Time{}
	}
	a.Car.idle[id] = until
}

// describedCar is the car the single-car fields of the status are about: the
// one charging now, else the default car.
func (a *App) describedCar(assigned []Car, cs []charger.Charger) (Car, bool) {
	byID := chargersByID(cs)
	for _, c := range assigned {
		if byID[c.ChargerID].Charging() {
			return c, true
		}
	}
	c, err := a.DefaultCar()
	return c, err == nil
}

// carChargeSeveral is the start and stop buttons with several cars. Without a
// charger id, start is for the described car and stop for the one charging.
// Starting a car pauses the one that is charging.
func (a *App) carChargeSeveral(ctx context.Context, action, id string, assigned []Car) error {
	// Not while a check is deciding, or between the pause and the start here.
	carCheckMu.Lock()
	defer carCheckMu.Unlock()
	now := time.Now().In(a.Location)
	carMu.Lock()
	cs, session := slices.Clone(a.Car.Chargers), a.Car.session
	carMu.Unlock()
	byID := chargersByID(cs)
	byCharger := map[string]Car{}
	for _, c := range assigned {
		byCharger[c.ChargerID] = c
	}
	if id == "" && action == "stop" {
		for _, c := range assigned {
			if byID[c.ChargerID].Charging() {
				id = c.ChargerID
				break
			}
		}
		if id == "" {
			return errors.New("the car is not charging")
		}
	}
	if id == "" {
		if c, ok := a.describedCar(assigned, cs); ok {
			id = c.ChargerID
		}
	}
	car, mine := byCharger[id]
	ch, ok := byID[id]
	if !mine || !ok {
		return errors.New("no car is set up on that charger (Settings → Car)")
	}
	switch action {
	case "start":
		if !ch.Connected() || ch.Charging() {
			return errors.New("no connected charger to start")
		}
		var others []charger.Charger
		for _, o := range cs {
			// A session just started may not report charging yet.
			if o.ID == id || !o.Charging() && o.ID != session {
				continue
			}
			if _, ours := byCharger[o.ID]; !ours || o.Paused == nil {
				return fmt.Errorf("%s is charging and the app can't pause it", chargerName(o))
			}
			others = append(others, o)
		}
		for _, o := range others {
			if !a.chargerCommand(ctx, o, charger.Pause, now) {
				return fmt.Errorf("pause on %s failed (see the activity log)", chargerName(o))
			}
		}
		if !a.chargerCommand(ctx, ch, charger.Resume, now) {
			return fmt.Errorf("start on %s failed (see the activity log)", chargerName(ch))
		}
		a.setCarSession(id, true, now)
		carMu.Lock()
		delete(a.Car.held, id)
		delete(a.Car.done, id)
		delete(a.Car.idle, id)
		carMu.Unlock()
		a.saveChargerState(now)
		a.LogEvent("car", "car", "start", fmt.Sprintf("%s: charging started from the app (%s while it charges)", car.Name, carBatteryNote(a.settings())), nil)
	case "stop":
		if !ch.Charging() {
			return errors.New("the car is not charging")
		}
		if !a.chargerCommand(ctx, ch, charger.Pause, now) {
			return fmt.Errorf("stop on %s failed (see the activity log)", chargerName(ch))
		}
		a.holdCharger(id, car, now)
		a.LogEvent("car", "car", "stop", car.Name+": charging stopped from the app", nil)
	default:
		return fmt.Errorf("unknown car action %q", action)
	}
	return nil
}

// holdCharger ends a session the user stopped and keeps the plan (or "now"
// mode) from starting it again for the rest of its turn.
func (a *App) holdCharger(id string, car Car, now time.Time) {
	current, _ := a.plannedCars(now)
	nowMode := a.settings().CarMode == "now"
	carMu.Lock()
	defer carMu.Unlock()
	if a.Car.session == id {
		a.Car.session, a.Car.manual = "", false
	}
	if nowMode || current == car.ID {
		if a.Car.held == nil {
			a.Car.held = map[string]bool{}
		}
		a.Car.held[id] = true
	}
}

// carModeSeveral reacts to a new charging mode: "now" starts the first car
// right away, "later" pauses the one charging so the plan places it.
func (a *App) carModeSeveral(ctx context.Context, mode string, assigned []Car) {
	if mode == "now" {
		carMu.Lock()
		a.Car.held, a.Car.idle = nil, nil
		carMu.Unlock()
		a.CarCheckNow()
		return
	}
	carCheckMu.Lock()
	defer carCheckMu.Unlock()
	now := time.Now().In(a.Location)
	carMu.Lock()
	cs, session := slices.Clone(a.Car.Chargers), a.Car.session
	// The start button's charge follows the plan again. The session itself
	// stays until its pause works: a car that rejects it because it is not
	// drawing yet must still keep the others waiting.
	a.Car.manual = false
	carMu.Unlock()
	byID := chargersByID(cs)
	for _, c := range assigned {
		// The app's own charge may not report charging yet: pause it too.
		ch, ok := byID[c.ChargerID]
		if ok && (ch.Charging() || ch.ID == session) && a.chargerCommand(ctx, ch, charger.Pause, now) {
			a.holdCharger(ch.ID, c, now)
			a.LogEvent("car", "car", "stop", c.Name+": charging paused — charging mode later, the plan charges it in its cheapest hours", nil)
			a.carResume(now)
		}
	}
}

// CarView is one car with its own charger, for the pages.
type CarView struct {
	ID            int
	Name          string
	ChargerID     string
	ChargerName   string
	OperatingMode int // 0 when the charger is not reporting
	SOC           *float64
	ReadyBy       string
	TargetSOC     float64
}

func carViews(assigned []Car, cs []charger.Charger, now time.Time) []CarView {
	byID := chargersByID(cs)
	var out []CarView
	for _, c := range assigned {
		ch := byID[c.ChargerID]
		v := CarView{ID: c.ID, Name: c.Name, ChargerID: c.ChargerID, ChargerName: ch.Name,
			OperatingMode: ch.OperatingMode, ReadyBy: c.ReadyBy, TargetSOC: planner.CarTargetSOC(c.MaxSOC)}
		if c.Fresh(now) {
			v.SOC = c.SOC
		}
		out = append(out, v)
	}
	return out
}
