package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"solar-planner/internal/ai"
	"solar-planner/internal/app"
	"solar-planner/internal/appconfig"
	"solar-planner/internal/charger"
	"solar-planner/internal/chart"
	"solar-planner/internal/live"
	"solar-planner/internal/planner"
	"solar-planner/internal/prices"
)

// The React single-page app built by web/ (Vite), embedded for serving.
//
//go:embed web/dist
var webFS embed.FS

var env = app.Env

// version is the build's version, set with -ldflags "-X main.version=…" (the
// commit in CI builds). A release image sets APP_VERSION on top of the
// commit's image, so the released version wins without a rebuild.
var version = "dev"

func appVersion() string {
	if v := strings.TrimSpace(env("APP_VERSION", "")); v != "" {
		return v
	}
	return version
}

const chatSystemPrompt = `You are a helpful assistant for a home battery charge planner. You help the user understand their solar and battery system, electricity prices, charge plan and measured savings. Answer questions clearly and concisely. When relevant, refer to the data provided. You can:
- Explain the current charge plan and why certain modes are scheduled
- Help understand electricity prices and when to charge or use battery
- Explain solar production forecasts
- Answer questions about battery state of charge and usage patterns
- Explain measured savings, including past days
- Suggest optimizations based on the data
Keep responses friendly and practical. Use markdown for formatting when helpful.
The "Current plan data" section covers the coming 24–48 hours only. Questions about earlier dates are answered from "Measured savings", which has per-day figures (newest first, up to 14 days). "saved_kr" compares each day with buying all consumption at that day's prices without solar or battery, so a day that charges the battery can be negative while the energy is still in the pack; battery_net_kwh (positive = charged) and saved_7day_kr explain that. If a date is missing from both sections, say the measurement is not available for that date.`

func main() {
	a := app.MustOpen()
	defer func() {
		if err := a.Close(); err != nil {
			log.Print(err)
		}
	}()
	creds, pr, fc, pl := a.Creds, a.Prices, a.Forecast, a.Planner
	if err := a.SeedCar(); err != nil {
		log.Printf("car: %v", err)
	}
	if !a.Cred.GrowattConfigured() {
		log.Print("no inverter connection set up; enter the Growatt serial server on the page under Connections")
	}

	// SIGTERM (a rollout, a drain) stops the control loops, hands the leader
	// lock on and lets the requests in flight finish.
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopSignals()

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	// The reverse proxy in front appends the client address to
	// X-Forwarded-For; believe it only from the peers TRUSTED_PROXIES names.
	trusted := parseTrustedProxies(env("TRUSTED_PROXIES", defaultTrustedProxies))
	r.Use(func(next http.Handler) http.Handler { // real client IP in the request log
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = clientIP(r, trusted)
			next.ServeHTTP(w, r)
		})
	})
	r.Use(func(next http.Handler) http.Handler { // request log, without health checks
		logged := middleware.Logger(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				next.ServeHTTP(w, r)
				return
			}
			logged.ServeHTTP(w, r)
		})
	})
	r.Use(middleware.Recoverer)
	timeout := middleware.Timeout(30 * time.Second)
	// Not for the long-lived /live sockets (the recorder's values and the
	// inverter settings page's).
	r.Use(func(next http.Handler) http.Handler {
		limited := timeout(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/live" || r.URL.Path == charger.Path || isLiveSettingsPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			limited.ServeHTTP(w, r)
		})
	})
	// Live values from the recorder's stream, relayed over a WebSocket. The
	// recorder owns the inverter connection; the web process only reads from
	// it (RECORDER_ADDR, the recorder's stream endpoint).
	hub := live.New(env("RECORDER_ADDR", "127.0.0.1:8081"))
	r.Handle("/live", hub)
	// The charger bridges (cmd/zaptec-bridge, cmd/foxess-bridge) connect here.
	r.Handle(charger.Path, a.ChargerHub)
	// The scheduled jobs are their own processes (the job commands with
	// -scheduled or -loop), not part of this process. It only runs a job on
	// demand: "Run now" on the status page and after a settings change.
	// The control loops run here: the overcurrent guard (it needs the
	// inverter's live values and is independent of the scheduled jobs), the
	// car reaction, and MQTT, which sends the live values and the planner's
	// state to the user's broker and takes its /set topics (Settings →
	// Connection → MQTT). They run in one web server at a time, the one that
	// holds the leader lock: during a rollout the old and the new pod both
	// serve pages. A read-only environment (CONTROL_ENABLED=false, staging)
	// leaves the house's devices to production: none of the loops run.
	loopsDone := make(chan struct{})
	if a.ReadOnly {
		log.Print("CONTROL_ENABLED=false: the guard, car, and MQTT loops are off and inverter writes are refused")
		close(loopsDone)
		// No car loop to react to the charger bridge: the pages follow it.
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-a.ChargerHub.Changed():
				case <-t.C:
				}
				a.CarCheckNow()
			}
		}()
	} else {
		go func() {
			defer close(loopsDone)
			a.RunLeader(ctx, func(ctx context.Context) {
				var wg sync.WaitGroup
				wg.Go(func() { a.RunGuard(ctx) })
				wg.Go(func() { a.RunCar(ctx) })
				wg.Go(func() { a.RunMQTT(ctx, hub.Listen, appVersion()) })
				wg.Wait()
			})
		}()
	}

	// Liveness for Docker: the database answers.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.DB.PingContext(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})

	// lastPlanRun is the plan job's latest run. Automatic control applies the
	// plan from the apply-plan job; this is only the plan's own freshness.
	lastPlanRun := func() *app.JobHealth {
		h, err := a.JobHealth()
		if err != nil {
			return nil
		}
		for i := range h {
			if h[i].Name == "plan" && h[i].HasRun {
				return &h[i]
			}
		}
		return nil
	}

	// ---------------------------------------------------------------- API
	api := chi.NewRouter()

	// Shared "shell" state the SPA shows on every page: the sidebar health
	// dot, the manual-override box, guard/car banners and AI lock. Polled.
	api.Get("/app", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().In(a.Location)
		data := map[string]any{
			"Now":            now,
			"PlannerEnabled": pl != nil,
			"SlotNumbers":    []int{1, 2, 3, 4},
			"AIConfigured":   a.AI != nil && a.AI.Configured(),
			"Guard":          a.GuardStatus(),
			"Car":            a.CarStatus(),
			"LastEvent":      a.LastEvent(),
			"Version":        appVersion(),
		}
		if h, err := a.JobHealth(); err == nil {
			state := "ok"
			for _, j := range h {
				if j.HasRun && j.Last.Status == "failed" {
					state = "failed"
					break
				}
				if j.Late {
					state = "late"
				}
			}
			data["HealthState"] = state
		}
		// The inverter's work mode for the sidebar (or its machine status
		// when that is not Normal); the live feed carries numbers only, so a
		// string value like "Load first" travels here.
		if st := a.CachedStatus(); st != nil {
			data["DeviceMode"] = app.DisplayMode(st, time.Now().In(a.Location))
		}
		if a.AI != nil {
			c := a.AI.Config()
			data["AIConfig"] = map[string]any{"Provider": c.Provider, "Model": c.Model, "BaseURL": c.BaseURL}
		}
		if a.AIStore != nil {
			if last, err := a.AIStore.Latest(); err == nil {
				data["AIReview"] = last
			}
		}
		if pl != nil {
			if ps, err := pl.Store().Settings(); err == nil {
				data["Control"] = ps
			}
			if ov, err := pl.Store().Override(); err == nil && ov != nil {
				data["Override"] = ov
				data["OverrideLabel"] = ov.Label()
				data["OverrideActive"] = ov.Active(now)
				data["AIOverrideActive"] = ov.Active(now) && ov.Kind == "ai"
			}
		}
		writeJSON(w, http.StatusOK, data)
	})

	// Overview: the charge plan, status card values and the AI/rules boxes.
	api.Get("/overview", overviewHandler(a, lastPlanRun))

	// Inverter: the recorder's stored history of the inverter page's topics.
	api.Get("/inverter", inverterHandler(a))
	// Overview → Energy flow: kWh per line for a period.
	api.Get("/energy", energyHandler(a))
	// The app's Energy tab: the recorded totals per day for the last N days.
	api.Get("/energy/days", energyDaysHandler(a, time.Now))
	// Inverter → Settings: the Growatt's holding registers read and written
	// over Modbus, and the raw register dump.
	routeInverterSettings(api, a)

	api.Get("/plan", planHandler(a, pl))

	api.Get("/prices", pricesHandler(pr))

	api.Get("/solar", solarHandler(fc))

	api.Get("/savings", func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		rep, err := a.SavingsReport(time.Now().In(a.Location))
		if err != nil {
			log.Printf("savings: %v", err)
			data["SavingsError"] = err.Error()
		}
		data["Savings"] = rep
		writeJSON(w, http.StatusOK, data)
	})

	api.Get("/health", healthHandler(a))

	// Start/stop the scheduled jobs (the Health page's buttons), and run one
	// now. Start only re-arms the dispatcher at the job's next cron time; use
	// /run for an immediate run.
	api.Post("/jobs/{name}/start", jobStateHandler(a, true))
	api.Post("/jobs/{name}/stop", jobStateHandler(a, false))
	api.Post("/jobs/{name}/run", jobRunHandler(a))
	// The iOS Car page: the coming hours' car plan. The charging history is
	// gone for now, but the shipped app asks for it.
	api.Get("/car/sessions", carSessionsHandler())
	api.Get("/car/plan", carPlanHandler(a))
	api.Post("/car/charge/{action}", func(w http.ResponseWriter, r *http.Request) {
		action := chi.URLParam(r, "action")
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		// With several cars, charger= (query or form) says which one.
		if err := a.CarCharge(ctx, action, r.FormValue("charger")); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	api.Post("/car/limit", carLimitHandler(a))
	api.Post("/car/surplus-grid", carSurplusGridHandler(a))
	// The Overview car card's charging mode: "now" authorizes charging
	// instantly (kept by the car loop, whatever the plan says), "later"
	// leaves charging to the plan's cheapest hours, "surplus" charges only
	// from solar power that would be exported.
	api.Post("/car/mode/{mode}", func(w http.ResponseWriter, r *http.Request) {
		mode := chi.URLParam(r, "mode")
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := a.CarSetMode(ctx, mode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode})
	})

	api.Get("/log", func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		if next, ok := nextPlanRun(time.Now().In(a.Location)); ok {
			data["NextRun"] = next
		}
		if a.Events != nil {
			es, err := a.Events.List(r.URL.Query().Get("kind"), 300)
			if err != nil {
				data["LogError"] = err.Error()
			}
			data["Events"] = es
		}
		if pl != nil {
			if plan, err := a.DisplayPlan(a.CachedStatus()); err == nil {
				data["Plan"] = plan
				now := time.Now().In(a.Location)
				var expected []planner.Block
				for _, b := range append(slices.Clone(plan.TableBlocks), plan.CarBlocks...) {
					if b.End.After(now) {
						expected = append(expected, b)
					}
				}
				slices.SortStableFunc(expected, func(x, y planner.Block) int { return x.Start.Compare(y.Start) })
				data["Expected"] = expected
			} else {
				data["LogError"] = err.Error()
			}
		}
		writeJSON(w, http.StatusOK, data)
	})

	api.Get("/settings", func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{"PlannerEnabled": pl != nil}
		if c, err := creds.Load(appconfig.Credentials{}); err == nil {
			data["Conn"] = c
		} else {
			data["ConnError"] = err.Error()
		}
		if pl != nil {
			ps, err := pl.Store().Settings()
			if err != nil {
				data["PlanError"] = err.Error()
			}
			data["PlannerSettings"] = ps
			data["GuardMaxW"] = ps.GuardMaxAmps * ps.GuardVoltage * float64(ps.GuardPhases)
			data["PlanRun"] = lastPlanRun()
			data["Control"] = ps
		}
		data["Car"] = a.CarStatus()
		data["MQTT"] = a.MQTTStatus()
		data["SlotNumbers"] = []int{1, 2, 3, 4}
		data["GridOperators"] = prices.GridOperators
		data["DefaultGridOperator"] = prices.DefaultGridOperator
		data["PriceAreas"] = prices.PriceAreas
		data["DefaultPriceArea"] = app.PriceArea("")
		writeJSON(w, http.StatusOK, data)
	})

	// ------------------------------------------------- Mutations (JSON)
	api.Mount("/integrations", integrationsAPI(a))
	api.Mount("/recorder", recorderAPI(a))
	api.Post("/connections/{service}", func(w http.ResponseWriter, r *http.Request) {
		service := chi.URLParam(r, "service")
		valid := false
		for _, s := range appconfig.ServiceNames {
			if s == service {
				valid = true
				break
			}
		}
		if !valid {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown service"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		c, err := creds.Load(appconfig.Credentials{})
		if err == nil {
			c, err = appconfig.FromServiceForm(service, r.PostForm, c)
		}
		if err == nil {
			err = creds.Save(c)
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}

		var problems []string
		switch service {
		case "inverter":
			// Rebuild the Growatt device (nil without an address) and check
			// it, read-only. The recorder picks the change up by itself; the
			// live view drops its cached values and reconnects.
			a.ConfigureGrowatt(c)
			hub.Restart()
			problems = append(problems, a.Inverter().Verify()...)
		case "solcast":
			fc.Configure(c.SolcastAPIKey, c.SolcastResourceID)
			if c.SolcastAPIKey != "" {
				if err := fc.Check(); err != nil {
					problems = append(problems, err.Error())
				} else {
					// fetch-solcast only runs every 3 h; fetch now (subject to
					// SOLCAST_REFRESH, the daily limit and the integration's
					// disabled/backoff state) so a new key shows a forecast
					// right away.
					go a.RunJob("fetch-solcast", "server", false)
				}
			}
		case "energidataservice":
			if pr != nil {
				op := prices.GridOperatorOrDefault(c.GridOperator)
				area := app.PriceArea(c.PriceArea)
				opChanged := op.GLN != pr.GridOperator().GLN
				areaChanged := area != pr.Area()
				if opChanged {
					pr.SetGridOperator(op)
				}
				if areaChanged {
					pr.SetArea(area)
				}
				if opChanged || areaChanged {
					// A new operator/area has nothing cached, so the jobs
					// fetch it now rather than at the next refresh
					// (subject to the integrations' disabled/backoff state).
					go func() {
						a.RunJob("fetch-prices", "server", false)
						if areaChanged {
							a.RunJob("fetch-carnot", "server", false)
						}
					}()
				}
			}
		case "carnot":
			if pr != nil {
				pr.SetCarnotKey(c.CarnotAPIKey, c.CarnotUser)
				pr.SetForecastHours(c.CarnotHours)
				if c.CarnotAPIKey != "" {
					if err := pr.CheckCarnot(c.CarnotAPIKey, c.CarnotUser); err != nil {
						problems = append(problems, err.Error())
					}
				}
			}
		case "mqtt":
			if err := a.ConfigureMQTT(c); err != nil {
				problems = append(problems, err.Error())
			}
		case "ai":
			a.ConfigureAI(c)
			if c.AIProvider != "" && c.AIAPIKey != "" {
				ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
				defer cancel()
				if err := a.AI.Check(ctx); err != nil {
					problems = append(problems, err.Error())
				}
			}
		}
		a.LogEvent("settings", "manual", "save", "connections saved: "+service, nil)
		log.Printf("connections: %s saved", service)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "problems": problems})
	})

	api.Post("/planner/settings", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// The car's own settings live on the car (/api/cars).
		for _, k := range []string{"car_capacity_kwh", "car_max_kw", "car_ready_by"} {
			r.PostForm.Del(k)
		}
		err := a.CheckAILock(time.Now().In(a.Location))
		if err == nil {
			err = pl.Store().UpdateSettings(func(st *planner.Settings) (err error) {
				*st, err = planner.FromForm(r.PostForm, *st)
				return err
			})
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		a.LogEvent("settings", "manual", "save", "planner settings saved", nil)
		replan(a)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	carRoutes(api, a, func() { replan(a) })

	api.Post("/planner/car-ready-by", carReadyByHandler(a, func() { replan(a) }))

	api.Post("/control", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		problems, err := a.SaveControl(func(st planner.Settings) (planner.Settings, error) {
			return planner.ControlFromForm(r.PostForm, st)
		}, "manual")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "problems": problems})
	})

	api.Post("/control/override", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		now := time.Now().In(a.Location)
		until := time.Time{}
		if d := r.PostForm.Get("duration"); d != "" && d != "until_cleared" {
			dur, err := time.ParseDuration(d)
			if err != nil || dur <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid override duration"})
				return
			}
			until = now.Add(dur)
		}
		if _, err := a.SetManualOverride(r.PostForm.Get("mode"), until, now); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	api.Post("/control/release", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if _, err := a.ClearOverride(time.Now().In(a.Location)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	api.Post("/guard/reset", guardResetHandler(a, pl != nil))

	api.Post("/planner/review", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		p, err := a.CurrentPlan()
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		id, err := a.StartAIReview(p)
		if err != nil {
			writeJSON(w, reviewErrorStatus(err), map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "running"})
	})

	api.Get("/planner/review/status", func(w http.ResponseWriter, r *http.Request) {
		if a.AIStore == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "AI store unavailable"})
			return
		}
		var (
			rev *ai.Review
			err error
		)
		if idStr := r.URL.Query().Get("id"); idStr != "" {
			if id, e := strconv.ParseInt(idStr, 10, 64); e == nil {
				rev, err = a.AIStore.Get(id)
			}
		}
		if rev == nil && err == nil {
			rev, err = a.AIStore.Latest()
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if rev == nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "none"})
			return
		}
		if reviewIsStale(rev, pl, a.ActiveAIPlan(time.Now().In(a.Location)) != nil) {
			// Stale: the review judged a plan that no longer exists, so its
			// outcome — e.g. a rejection the page would otherwise keep
			// showing — is not reported.
			writeJSON(w, http.StatusOK, map[string]any{"status": "none"})
			return
		}
		out := map[string]any{
			"id": rev.ID, "status": rev.Status, "provider": rev.Provider, "model": rev.Model,
			"summary": rev.Summary, "error": rev.Error, "applied": !rev.AppliedAt.IsZero(),
		}
		if rev.Suggestion != nil {
			out["risks"] = rev.Suggestion.Risks
			out["overrides"] = rev.Suggestion.Overrides
			out["expected_cost_kr"] = rev.Suggestion.ExpectedCostKR
		}
		writeJSON(w, http.StatusOK, out)
	})

	api.Post("/planner/apply-ai", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
		if err := a.ApplyAIReview(id, time.Now().In(a.Location)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	api.Post("/planner/end-ai", func(w http.ResponseWriter, r *http.Request) {
		if pl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if _, err := a.EndAIPlan(time.Now().In(a.Location)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	api.Post("/planner/dismiss-ai", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
		if _, err := a.DismissAIReview(id, time.Now().In(a.Location)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// Chat with AI about the plan.
	api.Post("/ai/chat", func(w http.ResponseWriter, r *http.Request) {
		if status, msg := aiChatGate(a); status != 0 {
			writeJSON(w, status, map[string]any{"error": msg})
			return
		}
		var req struct {
			Messages []ai.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request"})
			return
		}
		if len(req.Messages) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no messages"})
			return
		}

		// Build system prompt with current plan and savings data.
		p, planErr := a.CurrentPlan()
		systemPrompt := chatSystemPrompt
		if planErr == nil && p != nil {
			prompt, err := app.AIPrompt(p)
			if err == nil {
				systemPrompt += "\n\nCurrent plan data:\n" + prompt
			}
		}
		if rep, err := a.SavingsReport(time.Now().In(a.Location)); err == nil {
			if s, err := app.SavingsPrompt(rep, 14); err == nil && s != "" {
				systemPrompt += "\n\n" + s
			}
		}

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		reply, err := a.AI.Chat(ctx, systemPrompt, req.Messages)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"reply": reply})
	})

	r.Mount("/api", api)

	// ---------------------------------------------------------------- SPA
	// Serve the built React app: hashed assets straight from web/dist, and
	// index.html for every other path so client-side routing works.
	dist, err := fs.Sub(webFS, "web/dist")
	if err != nil {
		log.Fatalf("web assets: %v", err)
	}
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		log.Fatalf("web index: %v", err)
	}
	fileServer := http.FileServer(http.FS(dist))
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		// A real built asset (has a file extension and exists) is served as-is.
		if p := strings.TrimPrefix(r.URL.Path, "/"); p != "" {
			if f, err := dist.Open(p); err == nil {
				_ = f.Close()
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	})

	srv := &http.Server{Addr: env("LISTEN_ADDR", ":8080"), Handler: r}
	go func() {
		log.Printf("listening on %s", srv.Addr)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	stopSignals() // a second SIGTERM or Ctrl-C ends the process at once
	log.Print("stopping: handing the control loops on, then finishing the requests in flight")
	shutdown(srv, loopsDone)
}

// The stop sequence after SIGTERM, inside the pod's 30 s grace period.
const (
	// drainDelay keeps the server answering after SIGTERM while the proxy
	// in front still routes to it: the pod leaves the Service's endpoints at
	// SIGTERM, and Traefik takes a moment to notice.
	drainDelay = 5 * time.Second
	// loopsStopWait is how long the control loops get to finish a check
	// in progress (an inverter write) before the lock is let go with the
	// process.
	loopsStopWait = 15 * time.Second
	// requestsWait is how long the requests in flight get after that.
	requestsWait = 10 * time.Second
)

// shutdown waits for the control loops to stop and drainDelay to pass, then
// stops the server, giving the requests in flight requestsWait. Hijacked
// connections (the /live WebSocket) end with the process; the pages
// reconnect.
func shutdown(srv *http.Server, loopsDone <-chan struct{}) {
	drained := time.After(drainDelay)
	select {
	case <-loopsDone:
	case <-time.After(loopsStopWait):
		log.Print("stopping: the control loops didn't stop in time")
	}
	<-drained
	ctx, cancel := context.WithTimeout(context.Background(), requestsWait)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("stopping: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type slotsRange struct {
	Key, Label string
	From, To   time.Time
}

// parseChartRange returns the chart's time window: today, tomorrow, both, or
// today up to the end of the plan.
func parseChartRange(r *http.Request, p *planner.Plan, loc *time.Location) slotsRange {
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	tomorrow := today.AddDate(0, 0, 1)
	dayAfter := today.AddDate(0, 0, 2)

	switch r.URL.Query().Get("chart") {
	case "tomorrow":
		return slotsRange{
			Key:   "tomorrow",
			Label: "Tomorrow",
			From:  tomorrow,
			To:    dayAfter,
		}
	case "both": // today and tomorrow in one 48 h chart
		return slotsRange{
			Key:   "both",
			Label: "Today + tomorrow",
			From:  today,
			To:    dayAfter,
		}
	case "plan": // today to the plan's end, and at least all of tomorrow
		to := dayAfter
		if p.End.After(to) {
			to = p.End
		}
		return slotsRange{
			Key:   "plan",
			Label: "Whole plan",
			From:  today,
			To:    to,
		}
	default: // "today" or empty
		return slotsRange{
			Key:   "today",
			Label: "Today",
			From:  today,
			To:    tomorrow,
		}
	}
}

// parseSlotsRange filters the plan table without recomputing the plan.
func parseSlotsRange(r *http.Request, p *planner.Plan) (slotsRange, []planner.SlotView) {
	key := r.URL.Query().Get("range")
	hours := 24
	switch key {
	case "12h":
		hours = 12
	case "48h":
		hours = 48
	case "72h":
		hours = 72
	}
	rg := slotsRange{
		Key:   fmt.Sprintf("%dh", hours),
		Label: fmt.Sprintf("Next %d h", hours),
		From:  p.Start,
		To:    p.Start.Add(time.Duration(hours) * time.Hour),
	}
	var out []planner.SlotView
	for _, s := range p.Slots {
		if s.Start.Before(rg.From) || !s.Start.Before(rg.To) {
			continue
		}
		out = append(out, s)
	}
	return rg, out
}

// replan starts one plan rebuild in the background after a settings change,
// so the change takes effect at once instead of waiting for the plan job's
// next scheduled run (daily 14:00) or the drift check. Saves that follow each
// other while a rebuild runs share one follow-up run.
func replan(a *app.App) {
	if err := a.RunOnce("plan", "settings"); err != nil {
		log.Printf("settings: start a plan rebuild: %v", err)
	}
}

// reviewIsStale reports whether a review predates the current plan. Such a
// review judged a plan that has since been replaced, so its outcome — most
// visibly a rejection error the page would keep showing — is hidden. A review
// that was applied stays visible while its AI override is still active: the
// plan job re-reviews an applied plan at every rebuild, so a stale applied
// review next to an active override means the refresh itself failed and the
// user still needs the End-AI-plan button.
func reviewIsStale(rev *ai.Review, pl *planner.Service, activeAI bool) bool {
	if pl == nil || rev == nil || rev.Status == "running" {
		return false
	}
	doc, err := pl.Store().PlanDoc()
	if err != nil || doc == nil || !rev.CreatedAt.Before(doc.CreatedAt) {
		return false
	}
	return rev.AppliedAt.IsZero() || !activeAI
}

// nextPlanRun is when the plan job runs next. Its schedule fires it from the
// job's cron spec in the display time zone. ok is false when there is no plan
// job or it has no cron spec, and the page then shows no next run rather than
// "now".
func nextPlanRun(now time.Time) (time.Time, bool) {
	job, ok := app.JobByName("plan")
	if !ok || job.Cron == "" {
		return time.Time{}, false
	}
	return job.NextRun(now), true
}

// The request log is the only consumer of the client address: nothing
// authorises, rate limits or audits on it, so a spoofed value mislabels a log
// line and no more. chi's middleware.RealIP is deprecated because it trusts
// X-Forwarded-For from any peer and takes its leftmost hop, which the client
// itself sets; here the header is read only from a trusted peer and only its
// last hop, the one the proxy appended.
const defaultTrustedProxies = "127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fd00::/8"

// parseTrustedProxies reads a comma-separated list of IPs and CIDRs. Entries
// that do not parse are logged and skipped, so a typo cannot widen the list.
func parseTrustedProxies(spec string) []netip.Prefix {
	var out []netip.Prefix
	for _, f := range strings.Split(spec, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(f); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		log.Printf("TRUSTED_PROXIES: ignoring %q", f)
	}
	return out
}

// clientIP returns the address to log, without the port: the peer itself, or
// the last X-Forwarded-For hop when the peer is one of the trusted proxies.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	addr := peer.Addr().Unmap()
	for _, p := range trusted {
		if p.Contains(addr) {
			xff := r.Header.Get("X-Forwarded-For")
			if i := strings.LastIndexByte(xff, ','); i >= 0 {
				xff = xff[i+1:]
			}
			if ip, err := netip.ParseAddr(strings.TrimSpace(xff)); err == nil {
				return ip.Unmap().String()
			}
			break
		}
	}
	return addr.String()
}

// getHistoricalData returns historical prices and SOC for the chart.
func getHistoricalData(a *app.App, from, to time.Time) chart.HistoricalData {
	hist := chart.HistoricalData{
		SOC: make(map[int64]float64),
	}

	// Get historical prices
	if a.Prices != nil {
		if ps, err := a.Prices.Prices(from, to); err == nil {
			hist.Prices = ps
		}
	}

	// Get SOC measurements
	if a.Planner != nil {
		if pts, err := a.Planner.Store().SOC(from, to); err == nil {
			for _, p := range pts {
				hist.SOC[p.PeriodEnd.UnixMilli()] = p.Pct
			}
		}
		if ms, err := a.Planner.Store().ModeHistory(from, to); err != nil {
			log.Printf("mode history: %v", err)
		} else {
			hist.Modes = ms
		}
	}

	return hist
}

// overviewHandler serves GET /api/overview: the charge plan, status card values,
// the AI/rules boxes and the integration states the page alerts on.
func overviewHandler(a *app.App, lastPlanRun func() *app.JobHealth) http.HandlerFunc {
	pr, fc, pl := a.Prices, a.Forecast, a.Planner
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{}
		// The connection is looked up per request: it is the not-configured
		// placeholder until the serial server address is saved under
		// Connections, and a lookup at handler construction (server start)
		// would pin that state until a restart.
		st, stErr := a.Inverter().Status()
		if stErr == nil {
			data["Status"] = st
		} else {
			data["StatusError"] = stErr.Error()
		}
		batteryKWh, inverterKW := 25.0, 10.0
		if pl != nil {
			if set, err := pl.Store().Settings(); err == nil {
				batteryKWh, inverterKW = set.BatteryKWh, set.InverterKW
			}
		}
		if batteryKWh <= 0 {
			batteryKWh = 25
		}
		if inverterKW <= 0 {
			inverterKW = 10
		}
		data["BatteryKWh"] = batteryKWh
		data["GaugeMaxW"] = inverterKW * 1000
		if st != nil {
			data["BatteryRate"] = st.BatteryPowerW / (batteryKWh * 10)
		}
		if fc != nil {
			now := time.Now().In(a.Location)
			dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, a.Location)
			if acts, err := fc.Store().Actuals(dayStart, now); err == nil {
				total, peak := 0.0, 0.0
				for _, p := range acts {
					total += p.KW * 0.5
					if p.KW > peak {
						peak = p.KW
					}
				}
				data["SolarTodayKWh"] = total
				data["SolarPeakW"] = peak * 1000
			}
		}
		if pr != nil {
			if sum, err := pr.Summary(); err == nil && sum != nil && sum.Now != nil {
				data["PriceOre"] = sum.Now.Total * 100
			}
		}
		if pl != nil {
			plan, err := a.DisplayPlan(st) // the status read above; nil if that failed
			if err != nil {
				log.Printf("planner: %v", err)
				data["PlannerError"] = err.Error()
			}
			data["Plan"] = plan
			data["PlanRun"] = lastPlanRun()
			if plan != nil {
				rg := parseChartRange(r, plan, a.Location)
				data["ChartRange"] = rg
				hist := getHistoricalData(a, rg.From, rg.To)
				data["PlanChart"] = chart.PlanWindow(plan, rg.From, rg.To, hist)
				// The planner card lists the whole plan whatever day the chart
				// shows; no day-limited block list is sent, so the page can't
				// pick one up by mistake.
				data["TableBlocks"] = plan.TableBlocks
			}
		}
		// Every covered integration; the page alerts on the auto-disabled ones.
		data["Integrations"] = a.IntegrationStates()
		writeJSON(w, http.StatusOK, data)
	}
}

// guardResetHandler serves POST /api/guard/reset: the manual way out of an
// overcurrent guard trip.
func guardResetHandler(a *app.App, planner bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Dropping the overcurrent protection must not be one cross-site
		// form post away (the app has no login).
		if !sameSite(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-site request refused"})
			return
		}
		if !planner {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if err := a.ResetGuard(time.Now().In(a.Location)); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// carReadyByHandler saves only the car's ready-by time (the Overview's car
// card), so that card needs none of the other planner settings, and rebuilds
// the plan so the car's charging moves before the new deadline.
func carReadyByHandler(a *app.App, rebuild func()) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.Planner == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "planner disabled"})
			return
		}
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		v, err := planner.ParseReadyBy(r.PostForm.Get("car_ready_by"))
		if err == nil {
			err = a.CheckAILock(time.Now().In(a.Location))
		}
		if err == nil {
			// car_id picks one of several cars; without it, the default.
			id, _ := strconv.Atoi(r.PostForm.Get("car_id"))
			err = a.SetCarReadyBy(v, id)
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		detail := "car ready by: no deadline"
		if v != "" {
			detail = "car ready by " + v
		}
		a.LogEvent("settings", "manual", "save", detail, nil)
		rebuild()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "car_ready_by": v})
	}
}
