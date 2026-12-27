package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/appconfig"
	"solar-planner/internal/planner"
)

// fakeModbus serves zero registers over Modbus TCP until the test ends and
// returns its address: enough of a serial server for growatt.Status's reads
// (every unwritten register reads as zero, like the real one).
func fakeModbus(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				head := make([]byte, 7)
				for {
					if _, err := io.ReadFull(conn, head); err != nil {
						return
					}
					length := int(head[4])<<8 | int(head[5])
					pdu := make([]byte, length-1)
					if _, err := io.ReadFull(conn, pdu); err != nil {
						return
					}
					var reply []byte
					switch pdu[0] {
					case 3, 4:
						n := int(pdu[3])<<8 | int(pdu[4])
						reply = append([]byte{pdu[0], byte(n * 2)}, make([]byte, n*2)...)
					default:
						reply = []byte{pdu[0] | 0x80, 1}
					}
					out := []byte{head[0], head[1], 0, 0, byte((len(reply) + 1) >> 8), byte(len(reply) + 1), head[6]}
					if _, err := conn.Write(append(out, reply...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	return ln.Addr().String()
}

// Regression: the overview used to look the inverter connection up once at
// handler construction (server start), so a pod started before the serial
// server address was saved under Connections kept saying "no inverter is set
// up" until a restart, however long ago the save was.
func TestOverviewSeesALaterConfiguredInverter(t *testing.T) {
	a := openTestApp(t)
	h := overviewHandler(a, func() *app.JobHealth { return nil })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var before map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if before["StatusError"] == nil {
		t.Fatalf("want a status error while unconfigured, got status %v", before["Status"])
	}

	// A save under Connections rebuilds the connection in the running
	// process; the next overview request has to see it.
	a.ConfigureGrowatt(appconfig.Credentials{GrowattHost: fakeModbus(t), GrowattUnit: 1})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	var after map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after["StatusError"] != nil {
		t.Fatalf("status error after configuring: %v", after["StatusError"])
	}
	if after["Status"] == nil {
		t.Fatal("no status after configuring")
	}
}

// storeTestPlan stores a three day plan starting at the current half hour
// that alternates between a Battery first charge and Load first, so every day
// of it has blocks of its own.
func storeTestPlan(t *testing.T, a *app.App) *planner.Doc {
	t.Helper()
	start := time.Now().In(a.Location).Truncate(30 * time.Minute)
	doc := &planner.Doc{
		CreatedAt: start, SOC: 50, SOCKnown: true,
		Start: start, End: start.Add(72 * time.Hour), Hours: 72,
		Settings: planner.DefaultSettings(),
	}
	for i := 0; i < 144; i++ {
		s := start.Add(time.Duration(i) * 30 * time.Minute)
		doc.Slots = append(doc.Slots, planner.Slot{Start: s, End: s.Add(30 * time.Minute), Hours: 0.5,
			Buy: 1.5, Sell: 0.5, Load: 0.5})
		if i%8 < 2 {
			doc.Modes, doc.Rates, doc.Stops = append(doc.Modes, planner.BatteryFirst), append(doc.Rates, 60), append(doc.Stops, 95)
		} else {
			doc.Modes, doc.Rates, doc.Stops = append(doc.Modes, planner.LoadFirst), append(doc.Rates, 0), append(doc.Stops, 0)
		}
	}
	if err := a.Planner.Store().SavePlanDoc(doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// Regression: the Charge planner list on the Overview once followed the
// Today/Tomorrow chart toggle and showed only that day's blocks. The list must
// always cover the whole plan, so /api/overview sends the same full block list
// whatever day the chart is on, and no day-limited list the page could pick
// up instead.
func TestOverviewPlannerListIsNotLimitedByChartDay(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	doc := storeTestPlan(t, a)

	type block struct{ Start, End time.Time }
	var want []block
	for _, chart := range []string{"", "today", "tomorrow", "both"} {
		rec := httptest.NewRecorder()
		overviewHandler(a, func() *app.JobHealth { return nil }).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?chart="+chart, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("chart=%q: %d %s", chart, rec.Code, rec.Body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("chart=%q: %v", chart, err)
		}
		if _, ok := raw["ChartBlocks"]; ok {
			t.Fatalf("chart=%q: payload carries a day-limited ChartBlocks list again", chart)
		}
		var got struct {
			ChartRange  struct{ From, To time.Time }
			TableBlocks []block
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("chart=%q: %v", chart, err)
		}
		// The checks below measure the list against the chart's window, so
		// pin that window first; a missing range would make them pass
		// vacuously.
		now := time.Now().In(a.Location)
		day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, a.Location)
		if chart == "tomorrow" {
			day = day.AddDate(0, 0, 1)
		}
		to := day.AddDate(0, 0, 1)
		if chart == "both" {
			to = to.AddDate(0, 0, 1) // today + tomorrow
		}
		if !got.ChartRange.From.Equal(day) || !got.ChartRange.To.Equal(to) {
			t.Fatalf("chart=%q: ChartRange = %v–%v, want the day from %v", chart, got.ChartRange.From, got.ChartRange.To, day)
		}
		bl := got.TableBlocks
		if len(bl) < 2 {
			t.Fatalf("chart=%q: %d blocks, want the plan's blocks", chart, len(bl))
		}
		if !bl[len(bl)-1].End.Equal(doc.End) {
			t.Fatalf("chart=%q: list ends %v, want the plan's end %v", chart, bl[len(bl)-1].End, doc.End)
		}
		if bl[0].Start.After(time.Now()) {
			t.Fatalf("chart=%q: list starts %v, after now", chart, bl[0].Start)
		}
		// The plan reaches past both ends of the chart's window, so the
		// list must too.
		before, after := false, false
		for _, b := range bl {
			before = before || b.Start.Before(got.ChartRange.From)
			after = after || b.End.After(got.ChartRange.To)
		}
		if chart == "tomorrow" && !before {
			t.Fatalf("chart=tomorrow: no blocks before %v; the list was cut to the chart's day", got.ChartRange.From)
		}
		if !after {
			t.Fatalf("chart=%q: no blocks after %v; the list was cut to the chart's day", chart, got.ChartRange.To)
		}
		if want == nil {
			want = bl
			continue
		}
		if len(bl) != len(want) {
			t.Fatalf("chart=%q: %d blocks, want the same %d as the default chart", chart, len(bl), len(want))
		}
		for i := range bl {
			// The block in progress starts at the render's "now", so only its
			// end is the same between two requests.
			if (i > 0 && !bl[i].Start.Equal(want[i].Start)) || !bl[i].End.Equal(want[i].End) {
				t.Fatalf("chart=%q: block %d = %v–%v, want %v–%v", chart, i, bl[i].Start, bl[i].End, want[i].Start, want[i].End)
			}
		}
	}
}

// chart=plan is today up to the end of the plan, so the Overview's chart shows
// the plan's last level too: a 48 hour plan ends the day after tomorrow.
func TestOverviewPlanChartReachesThePlansEnd(t *testing.T) {
	a := openTestApp(t)
	if a.Planner == nil {
		t.Fatal("test app has no planner")
	}
	doc := storeTestPlan(t, a)
	rec := httptest.NewRecorder()
	overviewHandler(a, func() *app.JobHealth { return nil }).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview?chart=plan", nil))
	var got struct {
		ChartRange struct{ From, To time.Time }
		PlanChart  struct {
			End    int64
			Points []struct {
				T   int64
				SOC *float64
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	y, m, d := time.Now().In(a.Location).Date()
	if day := time.Date(y, m, d, 0, 0, 0, 0, a.Location); !got.ChartRange.From.Equal(day) {
		t.Errorf("the chart starts %v, want today %v", got.ChartRange.From, day)
	}
	if !got.ChartRange.To.Equal(doc.End) || got.PlanChart.End != doc.End.UnixMilli() {
		t.Errorf("the chart ends %v, want the plan's end %v", got.ChartRange.To, doc.End)
	}
	last := int64(0)
	for _, p := range got.PlanChart.Points {
		if p.SOC != nil {
			last = max(last, p.T)
		}
	}
	if last != doc.End.UnixMilli() {
		t.Errorf("the battery line ends %v, want the plan's end %v", time.UnixMilli(last), doc.End)
	}
}

// A plan that ends early (no prices yet) keeps the chart at today and tomorrow.
func TestPlanChartRangeCoversTomorrow(t *testing.T) {
	loc := time.UTC
	now := time.Now().In(loc)
	rg := parseChartRange(httptest.NewRequest(http.MethodGet, "/api/overview?chart=plan", nil),
		&planner.Plan{Start: now, End: now.Add(time.Hour)}, loc)
	if want := time.Date(now.Year(), now.Month(), now.Day()+2, 0, 0, 0, 0, loc); !rg.To.Equal(want) {
		t.Errorf("the chart ends %v, want %v", rg.To, want)
	}
}
