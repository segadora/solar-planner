package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"

	"solar-planner/internal/forecast"
	"solar-planner/internal/integrations"
	"solar-planner/internal/jobs"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
	"solar-planner/internal/solar"
)

// Job is one scheduled task. The same list is used by the commands in cmd/,
// the status page and its "Run now" (RunNow, in the web process). Cron is a
// five-field cron spec in the display time zone: when the job's command runs,
// either fired by a cron scheduler with -scheduled or as its own -loop
// process (docker-compose.yml runs every job that way, kept equal by
// TestComposeRunsEveryJob). A deployment's cron schedules must match these
// specs. Every is the average cadence of the job and the default
// lateness window: the health card flags a job as late when it hasn't run for
// LateAfter, or 3 × Every when LateAfter is zero.
type Job struct {
	Name      string // also the command name: cmd/<Name>
	Title     string
	Schedule  string // human readable, for the UI
	Cron      string // five-field cron spec, the times the job runs
	Every     time.Duration
	LateAfter time.Duration                            `json:",omitempty"`
	Run       func(a *App, force bool) (string, error) `json:"-"`
}

// NextRun is when the job runs next after now, from its cron spec (time.Date
// with Day()+1 semantics, so a DST change is handled). A job without a spec
// runs Every after now. ParseStandard is cheap; the log page and the
// dispatcher call this a few times a minute at most.
func (j Job) NextRun(now time.Time) time.Time {
	if j.Cron == "" {
		return now.Add(j.Every)
	}
	s, err := cron.ParseStandard(j.Cron)
	if err != nil {
		return now.Add(j.Every)
	}
	return s.Next(now)
}

var Jobs = []Job{
	{Name: "fetch-prices", Title: "Spot prices and tariffs (Energi Data Service)", Schedule: "every 15 min", Cron: "*/15 * * * *", Every: 15 * time.Minute, Run: fetchPrices},
	{Name: "fetch-carnot", Title: "Spot price forecast (Carnot)", Schedule: "every 30 min", Cron: "*/30 * * * *", Every: 30 * time.Minute, Run: fetchCarnot},
	// Solcast runs every 3 h at fixed local hours, at most one Solcast call
	// per run: 8 scheduled runs fall in every UTC day (CET and CEST), the
	// default SOLCAST_DAILY_LIMIT; on the spring DST day the 04:00 run is only
	// 2 h after 01:00 and is skipped. The 13:00 run gives the 14:00 plan a
	// fresh forecast. Saving a working key also runs it (main.go), subject to
	// the integration state, so a new key doesn't wait for a slot.
	// LateAfter: one missed slot plus an hour.
	{Name: "fetch-solcast", Title: "PV forecast (Solcast)", Schedule: "every 3 h", Cron: "0 1,4,7,10,13,16,19,22 * * *", Every: 3 * time.Hour, LateAfter: 4 * time.Hour, Run: fetchSolcast},
	{Name: "aggregator", Title: "Measured PV, load, grid and battery level", Schedule: "every 15 min", Cron: "5-59/15 * * * *", Every: 15 * time.Minute, Run: aggregate},
	// The plan runs once a day at 14:00, after tomorrow's spot prices are in.
	// LateAfter is the longest gap between runs (25 h across the autumn DST
	// change) plus 1 h: a single missed run turns the dot yellow, at the cost
	// of also flagging a run that was late by more than an hour (host
	// suspended, server down).
	{Name: "plan", Title: "Charge plan", Schedule: "daily 14:00", Cron: "0 14 * * *", Every: 24 * time.Hour, LateAfter: 26 * time.Hour, Run: runPlan},
	// plan-check fires at minutes 7/22/37/52 so it never shares a minute with
	// plan (:00) or the aggregator (:05).
	{Name: "plan-check", Title: "Plan check (battery drift from the plan)", Schedule: "every 15 min", Cron: "7-59/15 * * * *", Every: 15 * time.Minute, Run: runPlanCheck},
	{Name: "apply-plan", Title: "Apply the plan to the inverter", Schedule: "every minute", Cron: "* * * * *", Every: time.Minute, Run: applyPlan},
}

func JobByName(name string) (Job, bool) {
	for _, j := range Jobs {
		if j.Name == name {
			return j, true
		}
	}
	return Job{}, false
}

// errSkip marks an outcome that is not a failure (cache fresh, not configured).
func isSkip(err error) bool {
	return errors.Is(err, prices.ErrFresh) || errors.Is(err, forecast.ErrFresh) ||
		errors.Is(err, prices.ErrCarnotNotConfigured) || errors.Is(err, forecast.ErrNotConfigured) ||
		errors.Is(err, solar.ErrNotConfigured) || errors.Is(err, errPricesOff) ||
		errors.Is(err, errOnTrack) || errors.Is(err, ErrReadOnly) ||
		errors.Is(err, integrations.ErrDisabled) || errors.Is(err, integrations.ErrBackoff)
}

var errPricesOff = errors.New("prices are disabled (PRICES_ENABLED=false)")

// errOnTrack marks a plan check that found the battery where the plan expected
// it: the job did its work and nothing needed to change.
var errOnTrack = errors.New("the battery is on track")

func fetchPrices(a *App, force bool) (string, error) {
	if a.Prices == nil {
		return "", errPricesOff
	}
	msg, err := fetchPricesWith(a, force, a.Prices.FetchTariffs, a.Prices.FetchSpot)
	if err == nil {
		if m := a.replanOnPublished(); m != "" {
			msg += ", " + m
		}
	}
	return msg, err
}

// replanOnPublished makes the plan again when the stored plan priced half
// hours from Carnot's forecast that now have published Energi Data Service
// prices: the published price replaces the forecast, in the plan too, not
// just on the prices page. It reports what it did ("" = nothing to do).
func (a *App) replanOnPublished() string {
	if a.Planner == nil || a.Prices == nil {
		return ""
	}
	doc, err := a.Planner.Store().PlanDoc()
	if err != nil || doc == nil || !forecastPublished(doc, a.Prices.SpotKnownUntil) {
		return ""
	}
	if _, _, err := a.PlanJob(); err != nil {
		return "replan on published prices failed: " + err.Error()
	}
	return "replanned on published prices"
}

// forecastPublished reports whether doc has a forecast-priced half hour
// that the published spot prices (known until knownUntil()) now cover.
func forecastPublished(doc *planner.Doc, knownUntil func() (time.Time, error)) bool {
	if doc.ForecastFrom.IsZero() {
		return false
	}
	known, err := knownUntil()
	return err == nil && known.After(doc.ForecastFrom)
}

// fetchPricesWith is fetchPrices with the two fetches passed in.
//
// The Energi Data Service integration's outcome (backoff, automatic disable)
// is decided by the spot fetch alone, because spot prices are what the plan
// cannot do without; tariffs change a few times a year and a tariff outage
// must not switch spot prices off:
//
//	spot fetched      -> success (resets the streak)
//	spot failed       -> failure (counts)
//	spot fresh/skip   -> neither counts nor resets, whatever the tariffs did
//
// A tariff failure still makes the job fail (it shows on the Health card), it
// just is not counted against the integration.
func fetchPricesWith(a *App, force bool, fetchTariffs, fetchSpot func(force bool) error) (string, error) {
	now := timeNow()
	if err := a.integrationAllow(integrations.EnergiDataService, now, force); err != nil {
		return "", err
	}
	tErr := fetchTariffs(force)
	sErr := fetchSpot(force)
	var msgs []string
	var fail []string
	for _, e := range []struct {
		what string
		err  error
	}{{"tariffs", tErr}, {"spot", sErr}} {
		switch {
		case e.err == nil:
			msgs = append(msgs, e.what+" fetched")
		case isSkip(e.err):
			msgs = append(msgs, e.what+" fresh")
		default:
			fail = append(fail, e.what+": "+e.err.Error())
		}
	}
	if until, err := a.Prices.SpotKnownUntil(); err == nil && !until.IsZero() {
		msgs = append(msgs, "prices known until "+until.In(a.Location).Format("Mon 15:04"))
	}
	a.integrationResult(integrations.EnergiDataService, sErr, now) // spot only, see above
	if len(fail) > 0 {
		return "", errors.New(strings.Join(fail, "; "))
	}
	if tErr != nil && sErr != nil { // both skipped
		return "", fmt.Errorf("%w: %s", prices.ErrFresh, strings.Join(msgs, ", "))
	}
	return strings.Join(msgs, ", "), nil
}

func fetchCarnot(a *App, force bool) (string, error) {
	if a.Prices == nil {
		return "", errPricesOff
	}
	now := timeNow()
	if err := a.integrationAllow(integrations.Carnot, now, force); err != nil {
		return "", err
	}
	err := a.Prices.FetchCarnot(force)
	a.integrationResult(integrations.Carnot, err, now)
	if err != nil {
		return "", err
	}
	until, err := a.Prices.ForecastUntil()
	if err != nil {
		return "", err
	}
	return "forecast until " + until.In(a.Location).Format("Mon 15:04"), nil
}

func fetchSolcast(a *App, force bool) (string, error) {
	now := timeNow()
	if err := a.integrationAllow(integrations.Solcast, now, force); err != nil {
		return "", err
	}
	err := a.Forecast.FetchSolcast(force)
	a.integrationResult(integrations.Solcast, err, now)
	if err != nil {
		return "", err
	}
	return "forecast fetched", nil
}

// timeNow is the clock the jobs read; tests replace it so a half-hour bucket
// boundary cannot move under them.
var timeNow = time.Now

func aggregate(a *App, _ bool) (string, error) {
	return a.AggregateSince(a.Since)
}

// AggregateSince is the aggregator with an explicit lower bound: zero for
// the usual short windows, or the first imported day to rebuild the four
// 30-minute tables after a history import (aggregator -since).
func (a *App) AggregateSince(since time.Time) (string, error) {
	// The battery level comes first: a recorder that has no rows for it can
	// only feed soc_history with the level the app reads, and that read must
	// happen even when a sync below fails. Every sync runs anyway — one broken
	// source must not take the others down with it.
	var pct float64
	var sampled, noHistory bool
	var fails []error
	if a.Planner != nil {
		syncErr := a.Planner.SyncSOCSince(since)
		switch {
		case syncErr == nil:
		case errors.Is(syncErr, solar.ErrNoHistory):
			// No level will ever arrive for these half hours, so store the
			// measured one. The line repeats every run on purpose — each run
			// here is its own process, so logging only a change would lose it.
			noHistory = true
			log.Print("aggregator: the local recorder records no battery level history")
		default:
			// An unreadable recording is still a failure: only a topic
			// the recorder has no rows for is expected to be absent.
			fails = append(fails, fmt.Errorf("soc: %w", syncErr))
		}
		// A sync that succeeded can still have stored nothing: buckets that
		// average under the coverage rule (a unit that publishes the level
		// only every minute or two) are an empty window, not an error, and
		// the curve would quietly stop where the buckets do. sampleSOC fills
		// the half hour in progress — the one a recording can never have a
		// completed mean for yet — and checks that half hour itself before it
		// spends an inverter read, so a working history costs one read per
		// run at most and a half hour already sampled is left alone.
		if syncErr == nil || errors.Is(syncErr, solar.ErrNoHistory) {
			var serr error
			if pct, sampled, serr = a.sampleSOC(timeNow()); serr != nil {
				fails = append(fails, fmt.Errorf("soc sample: %w", serr))
			}
		}
	}
	if err := a.Forecast.SyncActualsSince(since); err != nil {
		fails = append(fails, fmt.Errorf("PV: %w", err))
	}
	if a.Planner != nil {
		if err := a.Planner.SyncLoadSince(since); err != nil {
			fails = append(fails, fmt.Errorf("load: %w", err))
		}
	}
	note, err := a.syncGrid(since)
	if err != nil {
		fails = append(fails, fmt.Errorf("grid: %w", err))
	}
	if len(fails) > 0 {
		return "", syncErrors(fails)
	}
	msg := "PV, load, SOC and grid up to date"
	if sampled {
		if noHistory {
			msg = "PV, load and grid up to date; the local recorder records no battery level history"
		} else {
			// The normal case: the recorded history only ever holds complete
			// half hours, so the one in progress has no point until the
			// sampler fills it. Not a fault, and not worth flapping between
			// wordings every other run.
			msg = "PV, load and grid up to date; the half hour in progress has no recorded level yet"
		}
		msg += fmt.Sprintf(", stored the measured %.0f %%", pct)
	}
	return msg + note, nil
}

// syncErrors reports every sync that failed in one line while keeping what each
// failure wraps: the job's own classification (isSkip turns ErrNotConfigured
// into "skipped", so a fresh install is not recorded as broken) walks the chain.
// strings.Join would flatten it and lose that.
type syncErrors []error

func (e syncErrors) Error() string {
	msgs := make([]string, len(e))
	for i, err := range e {
		msgs[i] = err.Error()
	}
	return strings.Join(msgs, "; ")
}

func (e syncErrors) Unwrap() []error { return e }

// sampleSOC stores the battery level the app reads as the current half hour's
// soc_history point, unless that half hour already has one. A recording with no
// battery level would otherwise leave the measured curve stopping where the
// history stops. The level is measured — the same read the control path uses —
// and it never replaces a recorded value: SaveSOCSample only fills an empty
// half hour. It returns the level and whether it stored it; an error means the
// level could not be read or stored, which the job reports rather than logging
// into the void (a curve nobody records must not look healthy).
func (a *App) sampleSOC(now time.Time) (float64, bool, error) {
	if !a.hasInverter() || a.Planner == nil {
		return 0, false, nil
	}
	// The recorder's buckets are absolute half hours, the same ones SyncSOC
	// reads, so the half hour in progress is the one ending at this boundary.
	end := now.Truncate(30 * time.Minute).Add(30 * time.Minute)
	// A recorded point for this half hour wins; don't spend an inverter read
	// on a sample nothing would store. Asking about this bucket only — not
	// about the table's newest row, which a future-dated row (clock skew)
	// would push past every half hour and stall the sampler for good.
	has, err := a.Planner.Store().HasSOC(end)
	if err != nil {
		return 0, false, fmt.Errorf("read the stored level: %w", err)
	}
	if has {
		return 0, false, nil
	}
	st, err := a.inverter().Status()
	if err != nil {
		return 0, false, fmt.Errorf("read the level from the inverter: %w", err)
	}
	// A level outside 0–100 % is a bad reading, not a battery: store nothing
	// rather than a point the chart and the planner would believe.
	if !st.SOCKnown || math.IsNaN(st.SOCPercent) || math.IsInf(st.SOCPercent, 0) || st.SOCPercent < 0 || st.SOCPercent > 100 {
		return 0, false, fmt.Errorf("the inverter reports no usable battery level (%q)", st.SOC)
	}
	stored, err := a.Planner.Store().SaveSOCSample(planner.SOCPoint{PeriodEnd: end, Pct: st.SOCPercent}, now)
	if err != nil {
		return st.SOCPercent, false, fmt.Errorf("store the level: %w", err)
	}
	return st.SOCPercent, stored, nil
}

func runPlan(a *App, _ bool) (string, error) {
	_, msg, err := a.PlanJob()
	return msg, err
}

func runPlanCheck(a *App, _ bool) (string, error) {
	return a.PlanCheckJob()
}

func applyPlan(a *App, _ bool) (string, error) {
	return a.ApplyPlanJob()
}

// PlanSummary is the one-line outcome of the plan job.
func PlanSummary(p *planner.Plan) string {
	msg := fmt.Sprintf("%.0f h from battery %.0f %%, grid cost %.2f kr", p.Hours, p.SOC, p.Cost)
	if p.ChargeRate > 0 {
		msg += fmt.Sprintf(", Battery first rate %.0f %% stop %.0f %%", p.ChargeRate, p.StopCharge)
	}
	if p.OverrideActive && p.Override != nil {
		msg += ", override: " + p.Override.Label()
	}
	if !p.SOCKnown {
		msg += " (battery level unknown)"
	}
	return msg
}

// BuildPlanDoc computes a plan and returns the storable form. soc < 0 reads
// the battery level from the inverter.
func (a *App) BuildPlanDoc(soc float64) (*planner.Doc, error) {
	if a.Planner == nil {
		return nil, errPricesOff
	}
	known, current := soc >= 0, planner.LoadFirst
	if !known && a.hasInverter() {
		st, err := a.inverter().Status()
		switch {
		case errors.Is(err, solar.ErrNotConfigured):
			return nil, err
		case err != nil:
			log.Printf("plan: battery level unknown: %v", err)
		default:
			soc, known = st.SOCPercent, st.SOCKnown
			current = CurrentMode(st, time.Now().In(a.Location))
		}
	}
	if !known {
		soc = 0
	}
	doc, err := a.Planner.Build(soc, known, current, a.carPlanInputs()...)
	if err != nil {
		return nil, err
	}
	return &doc, nil
}

// carPlanInput is the car's part of the plan inputs: a plugged-in car with
// its state of charge. It is empty without a charger or a plugged-in car.
// The process running the car loop, and a read-only one (see CarCheckNow),
// use their memory. Any other process (the jobs) has no charger state of its
// own and reads what the web server stored; it is empty too while that is not
// kept fresh.
func (a *App) carPlanInput() planner.CarInput {
	now := time.Now().In(a.Location)
	set := a.settings()
	a.carRefresh(now)
	if !a.carControl(set) {
		return planner.CarInput{}
	}
	carMu.Lock()
	loop := a.Car.loop
	ci, _ := a.carInputLocked()
	carMu.Unlock()
	if !loop && !a.ReadOnly {
		ci, _, _ = a.storedCarInput(now)
		// The plug comes from the web server; the car's state from its row.
		if _, err := a.DefaultCar(); err == nil && ci.Plugged {
			carMu.Lock()
			own, _ := a.carInputLocked()
			carMu.Unlock()
			ci.SOC, ci.SOCKnown, ci.TargetSOC = own.SOC, own.SOCKnown, own.TargetSOC
		}
	}
	ci.Charging = ci.Plugged && a.carActive()
	return ci
}

// MakePlan plans from soc and renders it. This is the what-if path (`plan -soc
// 55`): nothing is stored, so it never moves the plan automatic control follows.
func (a *App) MakePlan(soc float64) (*planner.Plan, error) {
	doc, err := a.BuildPlanDoc(soc)
	if err != nil {
		return nil, err
	}
	return a.Planner.Render(*doc)
}

// CurrentPlan is the plan automatic control follows: the stored plan while it
// still has half hours ahead, otherwise a fresh one (which is stored). The plan
// job rebuilds it at each plan run (daily 14:00) and the drift check when
// the battery leaves it,
// so this normally only renders what is already there.
func (a *App) CurrentPlan() (*planner.Plan, error) {
	return a.currentPlan(nil)
}

// DisplayPlan is CurrentPlan for the pages: when st (a status the caller
// already has) carries a battery level, the stored modes are re-simulated from
// it so the chart and costs start at the real battery instead of the level the
// plan expected. A nil st or an unknown level renders the stored plan. The
// stored plan is not changed; control, the AI review and the drift check use
// CurrentPlan. It never reads the inverter itself.
func (a *App) DisplayPlan(st *solar.Status) (*planner.Plan, error) {
	return a.currentPlan(st)
}

// statusTTL is how long a page's inverter status may be reused.
const statusTTL = 20 * time.Second

// CachedStatus is the inverter status for pages that don't read it
// themselves, reused for statusTTL so page loads don't each cost an inverter
// round trip. It is nil when the status can't be read.
func (a *App) CachedStatus() *solar.Status {
	if !a.hasInverter() {
		return nil
	}
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	if a.statusVal != nil && time.Since(a.statusAt) < statusTTL {
		return a.statusVal
	}
	st, err := a.inverter().Status()
	if err != nil {
		return nil
	}
	a.statusVal, a.statusAt = st, time.Now()
	return st
}

func (a *App) currentPlan(st *solar.Status) (*planner.Plan, error) {
	if a.Planner == nil {
		return nil, errPricesOff
	}
	now := time.Now().In(a.Location)
	render := func(doc planner.Doc) (*planner.Plan, error) {
		if st != nil && st.SOCKnown && finite(st.SOCPercent) {
			ov, err := a.Planner.Store().Override()
			if err != nil {
				return nil, err
			}
			return a.Planner.RenderMeasured(doc, ov, now, st.SOCPercent)
		}
		return a.Planner.Render(doc)
	}
	doc, err := a.Planner.Store().PlanDoc()
	switch {
	case err != nil:
		log.Printf("plan: read the stored plan: %v", err)
	case doc != nil && doc.Covers(now):
		return render(*doc)
	}
	// No plan yet (first run) or none left: make one and keep it.
	fresh, err := a.BuildPlanDoc(-1)
	if err != nil {
		return nil, err
	}
	if err := a.Planner.Store().SavePlanDoc(fresh); err != nil {
		log.Printf("plan: store the new plan: %v", err)
	}
	return render(*fresh)
}

// RunJob runs one job, logs and records the outcome, and returns false if
// it failed. source is "cron" for scheduled runs (-scheduled and -loop) and "server" for a run the web server started.
func (a *App) RunJob(name, source string, force bool) bool {
	j, ok := JobByName(name)
	if !ok {
		log.Printf("unknown job %q", name)
		return false
	}
	start := time.Now()
	msg, err := j.Run(a, force)
	return a.Record(j.Name, source, start, msg, err)
}

// Record logs and stores the outcome of a job run that started at start.
// It returns false if the run failed.
func (a *App) Record(name, source string, start time.Time, msg string, err error) bool {
	r := jobs.Run{Job: name, Source: source, Started: start, Finished: time.Now(), Status: jobs.OK, Message: msg}
	switch {
	case err == nil:
		// A run that changed nothing is apply-plan's every-minute norm:
		// keep it out of the log unless LOG_DEBUG is on. The run is still
		// recorded for the health card either way.
		if strings.HasSuffix(msg, ": no change") {
			debugf("%s: ok %s", name, msg)
		} else {
			log.Printf("%s: ok %s", name, msg)
		}
	case isSkip(err):
		r.Status, r.Message = jobs.Skipped, err.Error()
		log.Printf("%s: skipped, %v", name, err)
	default:
		r.Status, r.Message = jobs.Failed, err.Error()
		log.Printf("%s: FAILED: %v", name, err)
	}
	if err := a.Jobs.Record(r); err != nil {
		log.Printf("%s: record run: %v", name, err)
	}
	return r.Status != jobs.Failed
}

// JobHealth is one row of the health card.
type JobHealth struct {
	Job
	jobs.Health
	Late    bool // no run for LateAfter (3 × Every when zero)
	Enabled bool // false when the user stopped the job; it is not scheduled
}

// late reports whether a job is overdue: it never ran, or its last run started
// longer ago than LateAfter (3 × Every when LateAfter is zero).
func late(j Job, h jobs.Health, now time.Time) bool {
	limit := j.LateAfter
	if limit == 0 {
		limit = 3 * j.Every
	}
	return !h.HasRun || now.Sub(h.Last.Started) > limit
}

func (a *App) JobHealth() ([]JobHealth, error) {
	now := time.Now()
	hs, err := a.Jobs.Health(now)
	if err != nil {
		return nil, err
	}
	enabledMap, err := a.Jobs.EnabledMap()
	if err != nil {
		return nil, err
	}
	out := make([]JobHealth, 0, len(Jobs))
	for _, j := range Jobs {
		h := hs[j.Name]
		// A job with no row in job_state (never touched) is enabled.
		enabled, ok := enabledMap[j.Name]
		enabled = !ok || enabled
		out = append(out, JobHealth{Job: j, Health: h, Late: enabled && late(j, h, now), Enabled: enabled})
	}
	return out, nil
}

// Main is the body of the job commands in cmd/: run one job, record it, and
// return the exit code (1 if it failed).
//
// A cron scheduler runs them with -scheduled: a job stopped on the status
// page then exits without running (Start/Stop is the job_state flag, the
// scheduler itself always fires). -loop keeps the process running and runs
// the job at every time of its cron spec until SIGTERM, which suits
// apply-plan (every minute) and a stack without a cron scheduler.
func Main(name string) int {
	force := flag.Bool("force", false, "fetch even if the cache is fresh (Solcast still respects its daily limit and a 429 earlier that UTC day)")
	since := flag.String("since", "", "with aggregator: rebuild the 30-minute tables from this day (YYYY-MM-DD, local time) or RFC3339, instead of the usual short windows")
	scheduled := flag.Bool("scheduled", false, "a scheduled run: skip it if the job is stopped on the status page")
	loop := flag.Bool("loop", false, "keep running: run the job at every time of its schedule until SIGTERM (implies -scheduled)")
	flag.Parse()
	log.SetFlags(log.Ltime)
	j, ok := JobByName(name)
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown job %q\n", name)
		return 2
	}
	sinceTime, err := parseSince(*since, name, time.Local)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *loop && *since != "" {
		fmt.Fprintln(os.Stderr, "-since and -loop don't go together")
		return 2
	}
	a, err := Open()
	if err != nil {
		log.Print(err)
		return 1
	}
	defer func() {
		if err := a.Close(); err != nil {
			log.Print(err)
		}
	}()
	a.Since = sinceTime
	if *loop {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		a.Loop(ctx, j, time.Now, WaitUntil)
		return 0
	}
	if *scheduled && !a.JobEnabled(name) {
		return 0
	}
	if !a.RunJob(name, "cron", *force) {
		return 1
	}
	return 0
}

// JobEnabled reports whether the job is started on the status page. A
// stopped job's scheduled runs are skipped without a record, as if they
// weren't scheduled. When the flag can't be read the job runs: a database
// that's down fails the run itself, and shows on the status page.
func (a *App) JobEnabled(name string) bool {
	on, err := a.Jobs.Enabled(name)
	if err != nil {
		log.Printf("%s: read the start/stop flag: %v; running", name, err)
		return true
	}
	if !on {
		log.Printf("%s: stopped on the status page; not running", name)
	}
	return on
}

// Loop runs the job at every time of its cron spec (in the process's time
// zone, TZ) until ctx is done, skipping the times it is stopped on the
// status page. A run that overruns the next time makes that time be
// skipped (cron semantics: runs never overlap). now
// and wait are parameters so a fake clock can test it.
func (a *App) Loop(ctx context.Context, j Job, now func() time.Time, wait func(context.Context, time.Time) bool) {
	sched, err := cron.ParseStandard(j.Cron)
	if err != nil {
		log.Printf("%s: bad cron spec %q: %v", j.Name, j.Cron, err)
		return
	}
	log.Printf("%s: running %s (%s)", j.Name, j.Schedule, j.Cron)
	for {
		if !wait(ctx, sched.Next(now())) {
			return
		}
		if a.JobEnabled(j.Name) {
			a.RunJob(j.Name, "cron", false)
		}
	}
}

// WaitUntil blocks until at, and reports false when ctx is done first. It
// is the wait of Loop, exported for a command (cmd/plan) that loops its job
// with its own flags around it.
func WaitUntil(ctx context.Context, at time.Time) bool {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// parseSince reads aggregator -since: an RFC3339 instant, or a YYYY-MM-DD
// local day (midnight in loc). It is accepted for the aggregator only, because
// that is the job that rebuilds the 30-minute tables; every other job would
// ignore it, so accepting it there would silently do nothing.
func parseSince(value, job string, loc *time.Location) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if job != "aggregator" {
		return time.Time{}, fmt.Errorf("-since is only for the aggregator, not %s", job)
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	d, err := time.ParseInLocation("2006-01-02", value, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("-since %q is neither YYYY-MM-DD nor RFC3339", value)
	}
	return d, nil
}
