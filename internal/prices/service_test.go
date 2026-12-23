package prices

import (
	"errors"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore(dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// fakeEDS stands in for the Energi Data Service client.
type fakeEDS struct {
	grid      []Tariff // returned for the grid operator query
	sys       []Tariff // returned for the Energinet query
	err       error
	gridCalls int
	sysCalls  int
	spotCalls []string // areas asked for
}

func (f *fakeEDS) tariffs(filter map[string][]string, _ *time.Location) ([]Tariff, error) {
	if f.err != nil {
		return nil, f.err
	}
	if filter["GLN_Number"][0] == EnerginetGLN {
		f.sysCalls++
		return f.sys, nil
	}
	f.gridCalls++
	return f.grid, nil
}

func (f *fakeEDS) spot(area string, from, _ time.Time) ([]SpotPrice, error) {
	f.spotCalls = append(f.spotCalls, area)
	if f.err != nil {
		return nil, f.err
	}
	var ps []SpotPrice
	for t := from; t.Before(from.AddDate(0, 0, 3)); t = t.Add(time.Hour) {
		ps = append(ps, SpotPrice{Start: t.UTC(), Resolution: time.Hour, DKKPerMWh: 500})
	}
	return ps, nil
}

func newTestService(t *testing.T, op string) (*Service, *Store, *fakeEDS) {
	t.Helper()
	st := newTestStore(t)
	s := NewService(Config{Area: "DK2", Grid: GridOperatorOrDefault(op), VAT: 0.25, Location: time.UTC}, st)
	f := &fakeEDS{}
	s.fetchTariffList, s.fetchSpotList = f.tariffs, f.spot
	return s, st, f
}

func flat(v float64) (p [24]float64) {
	for h := range p {
		p[h] = v
	}
	return
}

func tariff(gln, code, note string, from, to time.Time, v float64) Tariff {
	return Tariff{GLN: gln, ChargeTypeCode: code, Note: note, ValidFrom: from, ValidTo: to, Prices: flat(v)}
}

func systemTariffs(from time.Time) []Tariff {
	var out []Tariff
	for _, n := range SystemTariffNotes {
		out = append(out, tariff(EnerginetGLN, n, n, from, time.Time{}, 0.1))
	}
	return out
}

func mustOp(t *testing.T, name string) GridOperator {
	t.Helper()
	op, ok := LookupGridOperator(name)
	if !ok {
		t.Fatalf("no operator %q", name)
	}
	return op
}

func TestLookupGridOperator(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"Radius", "Radius", true},
		{"  radius ", "Radius", true},
		{"TREFOR EL-NET", "TREFOR El-net", true},
		{"", DefaultGridOperator, true},
		{"Nope", "", false},
	} {
		op, ok := LookupGridOperator(tc.in)
		if ok != tc.ok || op.Name != tc.want {
			t.Errorf("LookupGridOperator(%q) = %q, %v; want %q, %v", tc.in, op.Name, ok, tc.want, tc.ok)
		}
	}
	if op := GridOperatorOrDefault("Nope"); op.Name != DefaultGridOperator || op.GLN != CeriusGLN {
		t.Errorf("GridOperatorOrDefault(unknown) = %+v, want Cerius", op)
	}
}

func TestGridOperatorsAreUnique(t *testing.T) {
	names, glns := map[string]bool{}, map[string]bool{}
	for _, op := range GridOperators {
		if op.Name == "" || op.GLN == "" || len(op.ChargeCodes) == 0 {
			t.Errorf("incomplete operator %+v", op)
		}
		if names[op.Name] || glns[op.GLN] {
			t.Errorf("duplicate operator %+v", op)
		}
		names[op.Name], glns[op.GLN] = true, true
	}
}

func TestNormalizeArea(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"DK1", "DK1", true},
		{" dk2 ", "DK2", true},
		{"", "", false},
		{"DK3", "", false},
		{"SE4", "", false},
	} {
		got, ok := NormalizeArea(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeArea(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNewServiceFallbacks(t *testing.T) {
	s := NewService(Config{Area: "nope", Location: time.UTC}, newTestStore(t))
	if s.Area() != DefaultArea {
		t.Errorf("area = %q, want %q", s.Area(), DefaultArea)
	}
	if g := s.GridOperator(); g.GLN != CeriusGLN {
		t.Errorf("grid = %+v, want Cerius", g)
	}
	s = NewService(Config{Area: "dk1", Grid: GridOperatorOrDefault("Radius"), Location: time.UTC}, newTestStore(t))
	if s.Area() != "DK1" || s.GridOperator().Name != "Radius" {
		t.Errorf("got %s / %s, want DK1 / Radius", s.Area(), s.GridOperator().Name)
	}
}

// Only the chosen operator's tariff is added, even when the cache holds
// another operator's rows; its tariff and rebate lines are summed.
func TestPriceUsesOnlyChosenOperator(t *testing.T) {
	s, _, _ := newTestService(t, "Radius")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	radius, cerius := mustOp(t, "Radius"), mustOp(t, "Cerius")
	tariffs := append(systemTariffs(from),
		tariff(radius.GLN, "DT_C_01", "", from, time.Time{}, 0.4),
		tariff(radius.GLN, "DT_C_01_R", "", from, time.Time{}, -0.1),
		tariff(cerius.GLN, "30TR_C_ET", "", from, time.Time{}, 9),
	)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	p := s.price(at, time.Hour, 1000, false, radius, tariffs)
	if diff := p.Grid - 0.3; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("Grid = %v, want 0.3 (Radius tariff + rebate, no Cerius)", p.Grid)
	}
	if !p.Complete || p.NoGrid {
		t.Errorf("Complete=%v NoGrid=%v, want true/false", p.Complete, p.NoGrid)
	}
	want := (1.0 + 0.3 + 0.3) * 1.25 // spot + grid + 3 system tariffs, incl. VAT
	if diff := p.Total - want; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("Total = %v, want %v", p.Total, want)
	}

	// An operator with no valid row: no grid tariff, flagged.
	p = s.price(at, time.Hour, 1000, false, mustOp(t, "N1"), tariffs)
	if p.Grid != 0 || !p.NoGrid || p.Complete {
		t.Errorf("other operator: Grid=%v NoGrid=%v Complete=%v, want 0/true/false", p.Grid, p.NoGrid, p.Complete)
	}

	// Expired rows count for nothing.
	expired := append(systemTariffs(from), tariff(radius.GLN, "DT_C_01", "", from, from.AddDate(0, 1, 0), 0.4))
	if p = s.price(at, time.Hour, 1000, false, radius, expired); !p.NoGrid || p.Grid != 0 {
		t.Errorf("expired tariff: Grid=%v NoGrid=%v, want 0/true", p.Grid, p.NoGrid)
	}
}

// The operator's feed-in tariff lines are summed into FeedIn and never into
// the buy price's grid tariff.
func TestPriceSumsFeedIn(t *testing.T) {
	s, _, _ := newTestService(t, "Cerius")
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cerius := mustOp(t, "Cerius")
	tariffs := append(systemTariffs(from),
		tariff(cerius.GLN, "30TR_C_ET", "", from, time.Time{}, 0.5),
		tariff(cerius.GLN, "30_C_I", "", from, time.Time{}, 0.02),
	)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	p := s.price(at, time.Hour, 1000, false, cerius, tariffs)
	if diff := p.Grid - 0.5; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("Grid = %v, want 0.5 (the feed-in line is not part of it)", p.Grid)
	}
	if diff := p.FeedIn - 0.02; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("FeedIn = %v, want 0.02", p.FeedIn)
	}
	if !p.Complete || p.NoGrid {
		t.Errorf("Complete=%v NoGrid=%v, want true/false", p.Complete, p.NoGrid)
	}

	// An operator without feed-in codes leaves FeedIn at 0; its own tariff
	// still adds to the buy price.
	radius := mustOp(t, "Radius")
	tariffs = append(tariffs, tariff(radius.GLN, "DT_C_01", "", from, time.Time{}, 0.4))
	p = s.price(at, time.Hour, 1000, false, radius, tariffs)
	if p.FeedIn != 0 || p.Grid == 0 {
		t.Errorf("other operator: FeedIn=%v Grid=%v, want 0/nonzero", p.FeedIn, p.Grid)
	}
}

func TestSummaryFlagsMissingGridTariff(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	now := time.Now().UTC()
	today := midnight(now)
	var ps []SpotPrice
	for h := 0; h < 48; h++ {
		ps = append(ps, SpotPrice{Start: today.Add(time.Duration(h) * time.Hour), Resolution: time.Hour, DKKPerMWh: 500})
	}
	if err := st.SaveSpot("DK2", ps, now); err != nil {
		t.Fatal(err)
	}
	year := today.AddDate(-1, 0, 0)
	if err := st.SaveTariffs(append(systemTariffs(year),
		tariff(CeriusGLN, "30TR_C_ET", "", year, time.Time{}, 0.3)), now); err != nil {
		t.Fatal(err)
	}
	sum, err := s.Summary()
	if err != nil {
		t.Fatal(err)
	}
	if !sum.HasData || !sum.GridMissing || !sum.Incomplete {
		t.Fatalf("Radius without its tariff: HasData=%v GridMissing=%v Incomplete=%v, want all true", sum.HasData, sum.GridMissing, sum.Incomplete)
	}

	s.SetGridOperator(mustOp(t, "Cerius"))
	if sum, err = s.Summary(); err != nil {
		t.Fatal(err)
	}
	if sum.GridMissing || sum.Incomplete {
		t.Fatalf("Cerius with its tariff: GridMissing=%v Incomplete=%v, want false", sum.GridMissing, sum.Incomplete)
	}
}

func TestCoversGridTariff(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	month := 30 * 24 * time.Hour
	if err := st.SaveTariffs([]Tariff{
		tariff("expired", "x", "", now.Add(-2*month), now.Add(-month), 1),
		tariff("future", "x", "", now.Add(month), time.Time{}, 1),
		tariff("open", "x", "", now.Add(-month), time.Time{}, 1),
		tariff("bounded", "x", "", now.Add(-month), now.Add(month), 1),
	}, now); err != nil {
		t.Fatal(err)
	}
	for gln, want := range map[string]bool{"expired": false, "future": false, "open": true, "bounded": true, "none": false} {
		got, err := st.CoversGridTariff(gln, now)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("CoversGridTariff(%s) = %v, want %v", gln, got, want)
		}
	}
}

// FetchTariffs without force: which state leads to an API call.
func TestFetchTariffsSchedule(t *testing.T) {
	now := time.Now()
	month := 30 * 24 * time.Hour
	radius := mustOp(t, "Radius")
	valid := func() []Tariff { return []Tariff{tariff(radius.GLN, "DT_C_01", "", now.Add(-month), time.Time{}, 0.3)} }

	for _, tc := range []struct {
		name   string
		seed   func(st *Store)
		fetch  bool  // the API is called
		errIs  error // nil = success
		result []Tariff
	}{
		{
			name:   "nothing cached",
			seed:   func(*Store) {},
			fetch:  true,
			result: valid(),
		},
		{
			name: "valid tariff fetched an hour ago",
			seed: func(st *Store) {
				_ = st.SaveTariffs(valid(), now)
				_ = st.LogFetch(tariffKind(radius.GLN), now.Add(-time.Hour), 1, nil)
			},
			errIs: ErrFresh,
		},
		{
			name: "valid tariff fetched a day ago",
			seed: func(st *Store) {
				_ = st.SaveTariffs(valid(), now)
				_ = st.LogFetch(tariffKind(radius.GLN), now.Add(-25*time.Hour), 1, nil)
			},
			fetch:  true,
			result: valid(),
		},
		{
			// Finding 1: rows exist but have expired, and another operator
			// was fetched successfully minutes ago.
			name: "only expired rows, other operator fetched recently",
			seed: func(st *Store) {
				_ = st.SaveTariffs([]Tariff{tariff(radius.GLN, "DT_C_01", "", now.Add(-2*month), now.Add(-month), 0.3)}, now)
				_ = st.LogFetch("tariff", now.Add(-10*time.Minute), 4, nil)
				_ = st.LogFetch(tariffKind(CeriusGLN), now.Add(-10*time.Minute), 1, nil)
			},
			fetch:  true,
			result: valid(),
		},
		{
			name: "other operator tried a minute ago",
			seed: func(st *Store) {
				_ = st.LogFetch("tariff", now.Add(-time.Minute), 0, errors.New("boom"))
				_ = st.LogFetch(tariffKind(CeriusGLN), now.Add(-time.Minute), 0, errors.New("boom"))
			},
			fetch:  true,
			result: valid(),
		},
		{
			name: "this operator failed a minute ago",
			seed: func(st *Store) {
				_ = st.LogFetch(tariffKind(radius.GLN), now.Add(-time.Minute), 0, errors.New("boom"))
			},
			errIs: ErrFresh,
		},
		{
			// Finding 3: the last fetch found nothing; no new call for 3 h,
			// but a visible error instead of a silent skip.
			name: "last fetch found no tariff an hour ago",
			seed: func(st *Store) {
				_ = st.LogFetch(tariffKind(radius.GLN), now.Add(-time.Hour), 0, nil)
			},
			errIs: ErrNoGridTariff,
		},
		{
			name: "last fetch found no tariff 4 h ago",
			seed: func(st *Store) {
				_ = st.LogFetch(tariffKind(radius.GLN), now.Add(-4*time.Hour), 0, nil)
			},
			fetch:  true,
			result: valid(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, f := newTestService(t, "Radius")
			tc.seed(st)
			f.grid, f.sys = tc.result, systemTariffs(now.Add(-month))
			err := s.FetchTariffs(false)
			if called := f.gridCalls > 0; called != tc.fetch {
				t.Fatalf("API called = %v, want %v (err %v)", called, tc.fetch, err)
			}
			if (tc.errIs == nil && err != nil) || (tc.errIs != nil && !errors.Is(err, tc.errIs)) {
				t.Fatalf("err = %v, want %v", err, tc.errIs)
			}
			if tc.fetch {
				if ok, _ := st.CoversGridTariff(radius.GLN, now); !ok {
					t.Fatal("fetched tariff not cached")
				}
			}
		})
	}
}

// Finding 3: an operator whose filter matches nothing fails visibly and
// does not call the API on every job run.
func TestFetchTariffsEmptyResult(t *testing.T) {
	s, st, f := newTestService(t, "Radius")
	f.sys = systemTariffs(time.Now().AddDate(0, -1, 0))

	err := s.FetchTariffs(false)
	if !errors.Is(err, ErrNoGridTariff) {
		t.Fatalf("first fetch: err = %v, want ErrNoGridTariff", err)
	}
	if f.gridCalls != 1 || f.sysCalls != 1 {
		t.Fatalf("calls grid=%d sys=%d, want 1/1", f.gridCalls, f.sysCalls)
	}
	// The system tariffs are still cached.
	if ok, _ := st.CoversGridTariff(EnerginetGLN, time.Now()); !ok {
		t.Fatal("system tariffs not saved")
	}
	// The prices page's "tariff" kind records it as a success (the API
	// answered); the operator's missing tariff is flagged by the summary.
	if e := st.LastError("tariff"); e != "" {
		t.Fatalf("tariff LastError = %q, want empty", e)
	}
	// The next job runs report the error, not a silent skip, and make no
	// request.
	for range 3 {
		if err := s.FetchTariffs(false); !errors.Is(err, ErrNoGridTariff) {
			t.Fatalf("later run: err = %v, want ErrNoGridTariff", err)
		}
	}
	if f.gridCalls != 1 {
		t.Fatalf("%d grid calls, want 1", f.gridCalls)
	}
	// force always asks.
	_ = s.FetchTariffs(true)
	if f.gridCalls != 2 {
		t.Fatalf("%d grid calls after force, want 2", f.gridCalls)
	}
}

func TestFetchTariffsFailureIsRetried(t *testing.T) {
	s, st, f := newTestService(t, "Radius")
	f.err = errors.New("HTTP 503")
	if err := s.FetchTariffs(false); err == nil || errors.Is(err, ErrFresh) || errors.Is(err, ErrNoGridTariff) {
		t.Fatalf("err = %v, want the API error", err)
	}
	if e := st.LastError("tariff"); e == "" {
		t.Fatal("failure not logged")
	}
	// Within 5 min: skipped.
	if err := s.FetchTariffs(false); !errors.Is(err, ErrFresh) {
		t.Fatalf("retry within 5 min: err = %v, want ErrFresh", err)
	}
}

// Switching operators: the new one is fetched at once, switching back to
// one still cached and fresh is not.
func TestFetchTariffsSwitchOperator(t *testing.T) {
	s, _, f := newTestService(t, "Cerius")
	month := 30 * 24 * time.Hour
	start := time.Now().Add(-month)
	f.sys = systemTariffs(start)
	f.grid = []Tariff{tariff(CeriusGLN, "30TR_C_ET", "", start, time.Time{}, 0.3)}
	if err := s.FetchTariffs(false); err != nil {
		t.Fatal(err)
	}
	radius := mustOp(t, "Radius")
	s.SetGridOperator(radius)
	f.grid = []Tariff{tariff(radius.GLN, "DT_C_01", "", start, time.Time{}, 0.4)}
	if err := s.FetchTariffs(false); err != nil {
		t.Fatal(err)
	}
	if f.gridCalls != 2 {
		t.Fatalf("%d grid calls, want 2 (switch fetches at once)", f.gridCalls)
	}
	s.SetGridOperator(mustOp(t, "Cerius"))
	if err := s.FetchTariffs(false); !errors.Is(err, ErrFresh) {
		t.Fatalf("switching back: err = %v, want ErrFresh", err)
	}
}

// A newly chosen area is fetched at once even though the other area was
// tried moments ago; an area with prices waits out the retry delay.
func TestFetchSpotNewArea(t *testing.T) {
	s, st, f := newTestService(t, "Cerius")
	now := time.Now()
	_ = st.LogFetch("spot", now.Add(-time.Minute), 0, errors.New("boom"))
	// DK2 has a few hours cached, not up to the wanted end.
	if err := st.SaveSpot("DK2", []SpotPrice{{Start: midnight(now.UTC()), Resolution: time.Hour, DKKPerMWh: 1}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.FetchSpot(false); !errors.Is(err, ErrFresh) {
		t.Fatalf("DK2 tried a minute ago: err = %v, want ErrFresh", err)
	}
	s.SetArea("DK1")
	if err := s.FetchSpot(false); err != nil {
		t.Fatalf("new area DK1: %v", err)
	}
	if len(f.spotCalls) != 1 || f.spotCalls[0] != "DK1" {
		t.Fatalf("spot calls = %v, want [DK1]", f.spotCalls)
	}
	if end, _ := st.LatestSpotEnd("DK1"); end.IsZero() {
		t.Fatal("DK1 prices not cached")
	}
	if end, _ := st.LatestSpotEnd("DK2"); !end.Equal(midnight(now.UTC()).Add(time.Hour)) {
		t.Fatalf("DK2 cache changed: %v", end)
	}
}

// A newly chosen area gets its Carnot forecast at once even though the
// other area was fetched moments ago, and the summary shows that area's
// own fetch time.
func TestFetchCarnotNewArea(t *testing.T) {
	s, _, _ := newTestService(t, "Radius")
	s.SetCarnotKey("key", "user")
	var calls []string
	s.fetchForecastList = func(_, _, area string) ([]SpotForecast, error) {
		calls = append(calls, area)
		now := time.Now().UTC().Truncate(time.Hour)
		var fs []SpotForecast
		for h := 0; h < 72; h++ {
			fs = append(fs, SpotForecast{Start: now.Add(time.Duration(h) * time.Hour), DKKPerMWh: 400})
		}
		return fs, nil
	}
	if err := s.FetchCarnot(false); err != nil {
		t.Fatalf("first DK2 fetch: %v", err)
	}
	if err := s.FetchCarnot(false); !errors.Is(err, ErrFresh) {
		t.Fatalf("DK2 just fetched: err = %v, want ErrFresh", err)
	}
	s.SetArea("DK1")
	if sum, err := s.Summary(); err != nil {
		t.Fatal(err)
	} else if !sum.ForecastUpdated.IsZero() {
		t.Fatalf("DK1 never fetched, ForecastUpdated = %v, want zero", sum.ForecastUpdated)
	}
	if err := s.FetchCarnot(false); err != nil {
		t.Fatalf("new area DK1: %v", err)
	}
	if len(calls) != 2 || calls[0] != "DK2" || calls[1] != "DK1" {
		t.Fatalf("Carnot calls = %v, want [DK2 DK1]", calls)
	}
	if until, _ := s.ForecastUntil(); until.IsZero() {
		t.Fatal("DK1 forecast not cached")
	}
	if sum, err := s.Summary(); err != nil {
		t.Fatal(err)
	} else if sum.ForecastUpdated.IsZero() {
		t.Fatal("DK1 fetched, ForecastUpdated still zero")
	}
	if err := s.FetchCarnot(false); !errors.Is(err, ErrFresh) {
		t.Fatalf("DK1 just fetched: err = %v, want ErrFresh", err)
	}
}

// forecastHours returns 72 hourly Carnot forecasts from start at 400 DKK/MWh.
func forecastHours(start time.Time) []SpotForecast {
	var fs []SpotForecast
	for h := 0; h < 72; h++ {
		fs = append(fs, SpotForecast{Start: start.Add(time.Duration(h) * time.Hour), DKKPerMWh: 400})
	}
	return fs
}

// spotHours returns n hourly published spot prices from start at 500 DKK/MWh.
func spotHours(start time.Time, n int) []SpotPrice {
	var ps []SpotPrice
	for h := 0; h < n; h++ {
		ps = append(ps, SpotPrice{Start: start.Add(time.Duration(h) * time.Hour), Resolution: time.Hour, DKKPerMWh: 500})
	}
	return ps
}

// The forecast fills DefaultForecastHours (48) after the last published
// price, a set reach otherwise, and never overlaps a published price.
func TestPricesForecastReach(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	s.SetCarnotKey("key", "user")
	start := time.Now().UTC().Truncate(time.Hour)
	if err := st.SaveSpot("DK2", spotHours(start, 6), start); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveForecast("DK2", forecastHours(start), start); err != nil {
		t.Fatal(err)
	}
	known := start.Add(6 * time.Hour)
	count := func() (spot, fc int, last time.Time) {
		t.Helper()
		ps, err := s.Prices(start, start.Add(72*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			if p.Forecast {
				fc++
				if p.Start.Before(known) {
					t.Fatalf("forecast at %v overlaps the published prices (until %v)", p.Start, known)
				}
				last = p.End
			} else {
				spot++
			}
		}
		return
	}
	if spot, fc, last := count(); spot != 6 || fc != 48*4 || !last.Equal(known.Add(48*time.Hour)) {
		t.Fatalf("default reach: %d published, %d forecast to %v; want 6, 192 to %v", spot, fc, last, known.Add(48*time.Hour))
	}
	s.SetForecastHours(3)
	if _, fc, _ := count(); fc != 3*4 {
		t.Fatalf("reach 3 h: %d forecast intervals, want 12", fc)
	}
	// Without a Carnot key the cached forecast is not used.
	s.SetCarnotKey("", "")
	if _, fc, _ := count(); fc != 0 {
		t.Fatalf("no key: %d forecast intervals, want 0", fc)
	}
}

// Once tomorrow's spot prices are published the forecast goes on after them,
// and is fetched on its usual cadence.
func TestForecastFollowsPublishedTomorrow(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	s.SetCarnotKey("key", "user")
	calls := 0
	s.fetchForecastList = func(_, _, _ string) ([]SpotForecast, error) {
		calls++
		return forecastHours(time.Now().UTC().Truncate(time.Hour)), nil
	}
	today := midnight(time.Now().UTC())
	end := today.AddDate(0, 0, 2)
	if err := st.SaveSpot("DK2", spotHours(today, 48), today); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveForecast("DK2", forecastHours(end), today); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Prices(today, end.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 48+24*4 {
		t.Fatalf("%d intervals, want 48 published hours and 24 forecast hours in quarters", len(ps))
	}
	for i, p := range ps {
		if p.Forecast != (i >= 48) || i > 0 && !p.Start.Equal(ps[i-1].End) {
			t.Fatalf("interval %d at %v: forecast %v, after one ending %v", i, p.Start, p.Forecast, ps[max(i-1, 0)].End)
		}
	}
	if err := s.FetchCarnot(false); err != nil || calls != 1 {
		t.Fatalf("FetchCarnot(false) = %v after %d calls, want a fetch", err, calls)
	}
	if err := s.FetchCarnot(false); !errors.Is(err, ErrFresh) || calls != 1 {
		t.Fatalf("FetchCarnot(false) again = %v after %d calls, want ErrFresh and no new call", err, calls)
	}
}

// Published spot prices replace the forecast: saving them deletes the
// forecast hours they cover, and a later Carnot fetch does not bring a
// forecast back for a published hour.
func TestPublishedReplacesForecast(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	s.SetCarnotKey("key", "user")
	start := time.Now().UTC().Truncate(time.Hour)
	if err := st.SaveForecast("DK2", forecastHours(start), start); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSpot("DK2", spotHours(start, 10), start); err != nil {
		t.Fatal(err)
	}
	fs, err := st.Forecast("DK2", start, start.Add(72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 62 || !fs[0].Start.Equal(start.Add(10*time.Hour)) {
		t.Fatalf("after publishing 10 h: %d forecast hours from %v, want 62 from %v", len(fs), fs[0].Start, start.Add(10*time.Hour))
	}
	// The other area's forecast is untouched.
	if err := st.SaveForecast("DK1", forecastHours(start), start); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSpot("DK2", spotHours(start, 12), start); err != nil {
		t.Fatal(err)
	}
	if fs, _ := st.Forecast("DK1", start, start.Add(72*time.Hour)); len(fs) != 72 {
		t.Fatalf("DK1 forecast hours = %d, want 72", len(fs))
	}

	s.fetchForecastList = func(_, _, _ string) ([]SpotForecast, error) { return forecastHours(start), nil }
	if err := s.FetchCarnot(true); err != nil {
		t.Fatal(err)
	}
	fs, _ = st.Forecast("DK2", start, start.Add(72*time.Hour))
	if len(fs) != 60 || !fs[0].Start.Equal(start.Add(12*time.Hour)) {
		t.Fatalf("after a Carnot fetch: %d forecast hours from %v, want 60 from %v", len(fs), fs[0].Start, start.Add(12*time.Hour))
	}
}
