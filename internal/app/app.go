// Package app builds the services from the environment and the PostgreSQL
// database. It is shared by the web server and the commands in cmd/.
package app

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // DISPLAY_TZ works in minimal containers

	"solar-planner/internal/activity"
	"solar-planner/internal/ai"
	"solar-planner/internal/appconfig"
	"solar-planner/internal/charger"
	"solar-planner/internal/db"
	"solar-planner/internal/evopt"
	"solar-planner/internal/forecast"
	"solar-planner/internal/growatt"
	"solar-planner/internal/guard"
	"solar-planner/internal/integrations"
	"solar-planner/internal/jobs"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
	"solar-planner/internal/recorder"
	"solar-planner/internal/savings"
	"solar-planner/internal/solar"
)

type App struct {
	// ReadOnly is CONTROL_ENABLED=false (staging): nothing is written to the
	// inverter or the charger, and the guard, car and MQTT loops don't
	// start. The planner still plans.
	ReadOnly bool

	Location *time.Location
	DB       *sql.DB
	Creds    *appconfig.Store
	Cred     appconfig.Credentials // as loaded at start

	// inverterWired: the inverter connection is part of this app (Open);
	// without it (tests that set no fake) the jobs skip inverter reads.
	inverterWired bool
	RecSettings   *recorder.SettingsStore // retention
	Raw           *recorder.Store         // the recorder's tables (written by the recorder service)
	// Since is aggregator -since: the explicit lower bound for its four
	// 30-minute table rebuilds, so a one-time import reaches the planner. Zero
	// keeps the jobs' normal short windows. Only the command sets it.
	Since time.Time

	Prices       *prices.Service     // nil if PRICES_ENABLED=false
	Forecast     *forecast.Service   // Solcast forecast + measured PV
	Planner      *planner.Service    // nil if prices are disabled
	Jobs         *jobs.Store         // job run history for the health card
	Events       *activity.Store     // planner action log
	Integrations *integrations.Store // disable switch and failure backoff per outside service
	AI           *ai.Service         // nil when no AI provider is configured
	AIStore      *ai.Store
	Savings      *savings.Store // measured grid exchange for the savings page

	GuardMu        sync.Mutex
	GuardState     guard.State
	GuardApplied   bool
	GuardLastAt    time.Time
	GuardLastValue float64 // W
	// Failure streak of the guard action (its 10 s retries log once, then a
	// reminder at most every 10 min) and whether a success was logged. Under
	// GuardMu.
	guardStreak failStreak
	guardLogged bool
	// guardRestored is set once the stored tripped state has been read into
	// GuardState (the web process does it on its first check). Under GuardMu.
	guardRestored bool
	// guardGen is bumped by ResetGuard; a check that started before a reset
	// abandons itself instead of writing its stale state back. Under GuardMu.
	guardGen uint64
	// guardBlindSince is when the inverter status first couldn't be read
	// (fail-safe off); guardMetricMissingSince is when the guard's metric first
	// went missing while the status read worked. Zero while all is well. In
	// memory only on purpose: a restart starts counting again. Under GuardMu.
	guardBlindSince         time.Time
	guardMetricMissingSince time.Time
	// guardSettingsErr is set while the settings can't be read (logged once
	// per streak); guardRecordedAt is when a guard re-assert last extended
	// the mode history. Under GuardMu.
	guardSettingsErr bool
	guardRecordedAt  time.Time

	// Overrides for tests: the inverter connection used for control writes
	// and the pause between read-backs.
	inv   inverterAPI
	sleep func(time.Duration)

	runs runner // background runs of the web server (RunNow, RunOnce)

	statusMu  sync.Mutex // guards the cached status for the pages
	statusVal *solar.Status
	statusAt  time.Time

	// Growatt is the Modbus device when its serial server address is entered,
	// nil while it is not. Guarded by growattMu; rebuilt by ConfigureGrowatt
	// after a settings save.
	growatt   *growatt.Device
	growattMu sync.Mutex
	// growattKey is the saved connection the device was built from,
	// growattChecked when the saved one was last compared with it
	// (refreshInverter).
	growattKey     string
	growattChecked time.Time

	Car carState // the car charging reaction, guarded by carMu
	// Chargers is what the car loop controls; ChargerHub is the same thing
	// as the web server serves it to the bridges.
	Chargers   Chargers
	ChargerHub *charger.Hub

	// mqtt is the MQTT bridge while RunMQTT runs (in the web server that
	// holds the leader lock), else nil.
	mqtt atomic.Pointer[mqttBridge]
}

func Env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Open opens the database and builds all services. Nothing runs in the
// background; call the services' Run methods or Fetch/Sync functions.
func Open() (*App, error) {
	a := &App{ReadOnly: !controlEnabled()}
	a.ChargerHub = a.newChargerHub()
	a.Chargers = a.ChargerHub
	var err error
	if a.Location, err = time.LoadLocation(Env("DISPLAY_TZ", "Europe/Copenhagen")); err != nil {
		return nil, fmt.Errorf("DISPLAY_TZ: %w", err)
	}
	if a.DB, err = db.Open(db.DSN()); err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = a.DB.Close()
		}
	}()

	// API credentials are edited on the page and stored in the database. Values
	// from the environment are only used to seed an empty database.
	if a.Creds, err = appconfig.NewStore(a.DB); err != nil {
		return nil, err
	}
	a.Cred, err = a.Creds.Load(appconfig.Credentials{
		SolcastAPIKey:     os.Getenv("SOLCAST_API_KEY"),
		SolcastResourceID: os.Getenv("SOLCAST_RESOURCE_ID"),
		CarnotAPIKey:      os.Getenv("CARNOT_API_KEY"),
		CarnotUser:        os.Getenv("CARNOT_USER"),
		GridOperator:      os.Getenv("GRID_OPERATOR"),
	})
	if err != nil {
		return nil, fmt.Errorf("load credentials: %w", err)
	}
	cred := a.Cred
	if a.Jobs, err = jobs.NewStore(a.DB); err != nil {
		return nil, err
	}
	if a.Events, err = activity.NewStore(a.DB); err != nil {
		return nil, err
	}
	if a.Integrations, err = integrations.NewStore(a.DB); err != nil {
		return nil, err
	}
	if a.AIStore, err = ai.NewStore(a.DB); err != nil {
		return nil, err
	}
	if a.Savings, err = savings.NewStore(a.DB); err != nil {
		return nil, err
	}
	a.AI = ai.New(ai.Config{
		Provider: cred.AIProvider,
		APIKey:   cred.AIAPIKey,
		Model:    aiModel(cred.AIProvider, cred.AIModel),
		BaseURL:  cred.AIBaseURL,
	})

	a.inverterWired = true
	a.ConfigureGrowatt(cred)
	if a.RecSettings, err = recorder.NewSettingsStore(a.DB); err != nil {
		return nil, err
	}
	a.Raw = recorder.New(a.DB)

	// Electricity prices: DK1/DK2 spot + the chosen grid operator's tariffs
	// (Cerius by default) (+ Carnot forecast).
	if Env("PRICES_ENABLED", "true") == "true" {
		markup, _ := strconv.ParseFloat(Env("PRICE_SUPPLIER_MARKUP", "0"), 64)
		vat, _ := strconv.ParseFloat(Env("PRICE_VAT", "0.25"), 64)
		pstore, err := prices.NewStore(a.DB)
		if err != nil {
			return nil, err
		}
		a.Prices = prices.NewService(prices.Config{
			Area:           PriceArea(cred.PriceArea),
			Grid:           prices.GridOperatorOrDefault(cred.GridOperator),
			SupplierMarkup: markup,
			VAT:            vat,
			Location:       a.Location,
		}, pstore)
		a.Prices.SetCarnotKey(cred.CarnotAPIKey, cred.CarnotUser)
		a.Prices.SetForecastHours(cred.CarnotHours)
	}

	// Solcast forecast + measured PV. Works without a Solcast key too (then
	// only the measured PV is collected).
	refresh, err := time.ParseDuration(Env("SOLCAST_REFRESH", "3h"))
	if err != nil {
		return nil, fmt.Errorf("SOLCAST_REFRESH: %w", err)
	}
	limit, _ := strconv.Atoi(Env("SOLCAST_DAILY_LIMIT", "8"))
	fstore, err := forecast.NewStore(a.DB)
	if err != nil {
		return nil, err
	}
	fc := forecast.NewService(forecast.Config{
		APIKey:     cred.SolcastAPIKey,
		ResourceID: cred.SolcastResourceID,
		Refresh:    refresh,
		DailyLimit: limit,
		Hours:      168,
		Location:   a.Location,

		// Measured PV, read from the local recorder as 30 min means aligned
		// with Solcast's periods (bucket start + 30 min = period end).
		Actuals:         a.pvActuals,
		ActualsBackfill: 30 * 24 * time.Hour,
	}, fstore)
	a.Forecast = fc

	// Planner: suggested work mode per 30 min from prices, PV forecast and
	// past consumption. Suggestions only; nothing is written to the inverter.
	if a.Prices != nil {
		plstore, err := planner.NewStore(a.DB)
		if err != nil {
			return nil, err
		}
		cfg := planner.Config{
			Location:  a.Location,
			Prices:    a.Prices.Prices,
			Optimizer: evopt.New(Env("OPTIMIZER_URL", "")),
			LoadHistory: func(from, to time.Time) ([]planner.LoadPoint, error) {
				pts, err := a.history(solar.TopicLoad, from, to)
				if err != nil {
					return nil, err
				}
				out := make([]planner.LoadPoint, 0, len(pts))
				for _, p := range pts {
					if end := p.Start.Add(30 * time.Minute); !end.After(to) {
						out = append(out, planner.LoadPoint{PeriodEnd: end, KW: p.Value / 1000})
					}
				}
				return out, nil
			},
			SOCHistory: socHistory(a.history),
			PV: func(from, to time.Time) ([]forecast.Period, error) {
				id := fc.ResourceID()
				if id == "" {
					return nil, nil
				}
				return fc.Store().Periods(id, from, to)
			},
		}
		a.Planner = planner.NewService(cfg, plstore)
	}
	ok = true
	return a, nil
}

func (a *App) Close() error { return a.DB.Close() }

// MustOpen is Open for commands: it exits on error.
func MustOpen() *App {
	a, err := Open()
	if err != nil {
		log.Fatal(err)
	}
	return a
}

// ConfigureAI applies saved AI credentials without a restart.
func (a *App) ConfigureAI(c appconfig.Credentials) {
	if a.AI == nil {
		a.AI = ai.New(ai.Config{})
	}
	a.AI.Configure(ai.Config{
		Provider: c.AIProvider,
		APIKey:   c.AIAPIKey,
		Model:    aiModel(c.AIProvider, c.AIModel),
		BaseURL:  c.AIBaseURL,
	})
}

func aiModel(provider, model string) string {
	if model != "" {
		return model
	}
	switch provider {
	case "claude":
		return "claude-sonnet-4-5"
	case "deepseek":
		return "deepseek-chat"
	}
	return ""
}

// socHistory reads the battery level's recorded history through history. It is
// the one place the two are joined, so the job and the tests exercise the same
// path: a recorder with no rows for the level reports ErrNoHistory, which is
// what lets aggregator store the measured level instead.
func socHistory(history historyFunc) func(from, to time.Time) ([]planner.SOCPoint, error) {
	return func(from, to time.Time) ([]planner.SOCPoint, error) {
		pts, err := history(solar.TopicSOC, from, to)
		if err != nil {
			return nil, err
		}
		return socPoints(pts, to)
	}
}

// socPoints turns the recorder's half-hour buckets into soc_history points,
// ending each at the bucket's end. An empty window is not ErrNoHistory: a
// healthy history can simply have no points in the window (a new install, a
// pruned or lagging recorder), and treating that as "the recorder never
// records a level" would write samples into a history that works. Only a topic
// with no recorded rows at all means that, and Store.History reports it as
// ErrNoHistory by itself.
func socPoints(pts []solar.HistoryPoint, to time.Time) ([]planner.SOCPoint, error) {
	out := make([]planner.SOCPoint, 0, len(pts))
	for _, p := range pts {
		if end := p.Start.Add(30 * time.Minute); !end.After(to) {
			out = append(out, planner.SOCPoint{PeriodEnd: end, Pct: p.Value})
		}
	}
	return out, nil
}

// PriceArea is the spot price area to use: the one saved on the settings
// page, else PRICE_AREA, else prices.DefaultArea.
func PriceArea(saved string) string {
	if a, ok := prices.NormalizeArea(saved); ok {
		return a
	}
	if a, ok := prices.NormalizeArea(Env("PRICE_AREA", prices.DefaultArea)); ok {
		return a
	}
	return prices.DefaultArea
}
