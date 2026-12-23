// Package evopttest is a stand-in for the optimizer in tests: it answers with
// a valid schedule that never charges from the grid unless a step demands it.
package evopttest

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"solar-planner/internal/evopt"
)

// Server is the fake. Reply, when set, replaces the schedule; Down makes
// every request fail.
type Server struct {
	*evopt.Client
	mu    sync.Mutex
	last  evopt.Request
	calls int
	down  bool
	reply func(evopt.Request) evopt.Result
}

func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{}
	h := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(h.Close)
	s.Client = evopt.New(h.URL)
	return s
}

// Last is the latest request and how many there have been.
func (s *Server) Last() (evopt.Request, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.calls
}

func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *Server) SetReply(f func(evopt.Request) evopt.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply = f
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	s.last = evopt.Request{}
	if err := json.NewDecoder(r.Body).Decode(&s.last); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply := SelfUse
	if s.reply != nil {
		reply = s.reply
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply(s.last))
}

// SelfUse charges from surplus PV and what the steps demand, and covers the
// load from the battery.
func SelfUse(r evopt.Request) evopt.Result {
	b := r.Batteries[0]
	var br evopt.BatteryResult
	var export []float64
	e := b.Initial
	for i, sec := range r.TimeSeries.Seconds {
		h := float64(sec) / 3600
		net := r.TimeSeries.PV[i] - r.TimeSeries.Load[i]
		want := math.Max(0, net)
		if len(b.Demand) > 0 {
			want = math.Max(want, b.Demand[i])
		}
		c := math.Max(0, math.Min(math.Min(want, b.ChargeMax*h), (b.Max-e)/r.EtaC))
		d := 0.0
		if c == 0 && net < 0 {
			d = math.Max(0, math.Min(math.Min(-net, b.DischargeMax*h), (e-b.Min)*r.EtaD))
		}
		e += c*r.EtaC - d/r.EtaD
		br.Charge, br.Discharge, br.Level = append(br.Charge, c), append(br.Discharge, d), append(br.Level, e)
		export = append(export, math.Max(0, net-c+d))
	}
	return evopt.Result{Status: "Optimal", Batteries: []evopt.BatteryResult{br}, GridExport: export}
}
