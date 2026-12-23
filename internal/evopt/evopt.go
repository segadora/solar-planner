// Package evopt is the client of evcc's optimizer
// (https://github.com/evcc-io/optimizer), the service that finds the cheapest
// battery schedule. Only the fields Solar Planner uses are here. Energies are
// Wh per time step, powers W and prices kr/Wh.
package evopt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// DefaultURL is a local optimizer (docker compose publishes it there).
const DefaultURL = "http://localhost:7050"

// timeout covers a solve: the service stops itself after its own
// OPTIMIZER_TIME_LIMIT (10 s) and the replies normally take under a second.
const timeout = 30 * time.Second

// ErrUnavailable marks every failure to get a schedule: the service can't be
// reached, refuses the request or finds no schedule.
var ErrUnavailable = errors.New("the optimizer gave no plan")

type Request struct {
	Strategy   Strategy   `json:"strategy"`
	Batteries  []Battery  `json:"batteries"`
	TimeSeries TimeSeries `json:"time_series"`
	EtaC       float64    `json:"eta_c"`
	EtaD       float64    `json:"eta_d"`
}

// Strategy decides between schedules that cost the same.
type Strategy struct {
	Charging    string `json:"charging_strategy"`
	Discharging string `json:"discharging_strategy"`
}

type Battery struct {
	ChargeFromGrid  bool    `json:"charge_from_grid"`
	DischargeToGrid bool    `json:"discharge_to_grid"`
	Capacity        float64 `json:"s_capacity"`
	Min             float64 `json:"s_min"`
	Max             float64 `json:"s_max"`
	Initial         float64 `json:"s_initial"`
	ChargeMin       float64 `json:"c_min"`
	ChargeMax       float64 `json:"c_max"`
	ChargeMaxImport float64 `json:"c_max_imp"` // the grid's share of ChargeMax
	DischargeMax    float64 `json:"d_max"`
	// Demand is the energy the battery must charge in each step, until it
	// is full.
	Demand []float64 `json:"p_demand,omitempty"`
	// EndValue is what a stored Wh is worth after the last step, kr.
	EndValue float64 `json:"p_a"`
}

type TimeSeries struct {
	Seconds []int     `json:"dt"`
	Load    []float64 `json:"gt"`
	PV      []float64 `json:"ft"`
	Buy     []float64 `json:"p_N"`
	Sell    []float64 `json:"p_E"`
}

type Result struct {
	Status     string          `json:"status"`
	Batteries  []BatteryResult `json:"batteries"`
	GridExport []float64       `json:"grid_export"`
}

type BatteryResult struct {
	Charge    []float64 `json:"charging_power"`    // Wh
	Discharge []float64 `json:"discharging_power"` // Wh
	Level     []float64 `json:"state_of_charge"`   // Wh at the end of the step
}

type Client struct {
	url  string
	http *http.Client
}

// New is a client of the optimizer at baseURL ("" = DefaultURL).
func New(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultURL
	}
	return &Client{url: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout}}
}

// Optimize returns the schedule for r. The result always has one battery per
// requested one, with a finite value for every step.
func (c *Client) Optimize(ctx context.Context, r Request) (*Result, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/optimize/charge-schedule", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "solar-planner")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return nil, fmt.Errorf("%w: %s: %s", ErrUnavailable, resp.Status, msg)
	}
	var out Result
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: read the reply: %w", ErrUnavailable, err)
	}
	// Feasible is a complete schedule that isn't proven to be the cheapest.
	if out.Status != "Optimal" && out.Status != "Feasible" {
		return nil, fmt.Errorf("%w: status %q", ErrUnavailable, out.Status)
	}
	if err := out.check(len(r.Batteries), len(r.TimeSeries.Seconds)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return &out, nil
}

// check rejects a schedule that doesn't answer every step: it controls a
// battery, so half an answer is none.
func (r *Result) check(batteries, steps int) error {
	if len(r.Batteries) != batteries {
		return fmt.Errorf("the schedule has %d batteries, want %d", len(r.Batteries), batteries)
	}
	series := [][]float64{r.GridExport}
	for _, b := range r.Batteries {
		series = append(series, b.Charge, b.Discharge, b.Level)
	}
	for _, s := range series {
		if len(s) != steps {
			return fmt.Errorf("the schedule has %d steps, want %d", len(s), steps)
		}
		for _, v := range s {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return errors.New("the schedule has a value that is no number")
			}
		}
	}
	return nil
}
