package prices

import (
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Area           string       // initial spot price area, "DK1" or "DK2"; see SetArea
	Grid           GridOperator // grid company; zero value = DefaultGridOperator
	SupplierMarkup float64      // DKK/kWh excl. VAT added by the electricity supplier
	VAT            float64      // e.g. 0.25
	Location       *time.Location
}

type Service struct {
	cfg    Config
	client *Client
	store  *Store

	mu         sync.Mutex
	grid       GridOperator // chosen on the settings page; see SetGridOperator
	area       string       // spot price area, chosen on the settings page; see SetArea
	carnotKey  string       // "" = no spot price forecast
	carnotUser string       // account e-mail, sent as the "username" header
	fcHours    int          // forecast reach past the last published price; see SetForecastHours

	// Energi Data Service calls; the client's methods, replaced in tests.
	fetchTariffList func(filter map[string][]string, loc *time.Location) ([]Tariff, error)
	fetchSpotList   func(area string, from, to time.Time) ([]SpotPrice, error)
	// Carnot call; CarnotForecast, replaced in tests.
	fetchForecastList func(apiKey, username, area string) ([]SpotForecast, error)
}

func NewService(cfg Config, store *Store) *Service {
	grid := cfg.Grid
	if grid.GLN == "" {
		grid = GridOperatorOrDefault("")
	}
	area, ok := NormalizeArea(cfg.Area)
	if !ok {
		area = DefaultArea
	}
	c := NewClient()
	return &Service{cfg: cfg, client: c, store: store, grid: grid, area: area,
		fetchTariffList: c.Tariffs, fetchSpotList: c.Spot, fetchForecastList: CarnotForecast}
}

// SetArea switches the spot price area (DK1 west / DK2 east of Storebælt).
// Spot prices and Carnot forecasts are cached per area, so the next
// FetchSpot/FetchCarnot fetches the new area even when the cache is
// otherwise fresh.
func (s *Service) SetArea(area string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.area = area
}

// Area is the spot price area currently in use.
func (s *Service) Area() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.area
}

// SetGridOperator switches the grid company whose tariff is added to the
// spot price (from the Energi Data Service card on the settings page).
// Tariffs are cached per GLN, so the next FetchTariffs fetches the new
// operator's tariffs even when the cache is otherwise fresh.
func (s *Service) SetGridOperator(op GridOperator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grid = op
}

// GridOperator is the grid company currently in use.
func (s *Service) GridOperator() GridOperator {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grid
}

// SetCarnotKey sets the Carnot API key and account e-mail (from Connections).
func (s *Service) SetCarnotKey(key, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.carnotKey, s.carnotUser = key, user
}

// DefaultForecastHours is how far Carnot's forecast reaches past the last
// published spot price unless the Carnot card says otherwise. Carnot's
// prediction gets less reliable the further out it goes, so the plan only
// leans on the first half day of it.
const DefaultForecastHours = 12

// MaxForecastHours is the longest reach that can be set: Carnot predicts 7
// days ahead.
const MaxForecastHours = 7 * 24

// SetForecastHours sets how many hours of Carnot's forecast follow the last
// published spot price (from the Carnot card). 0 or less means
// DefaultForecastHours.
func (s *Service) SetForecastHours(h int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fcHours = h
}

// tomorrowPublished reports whether the published spot prices (known until
// known) cover all of tomorrow, local time. Carnot's forecast is only used
// while they don't.
func (s *Service) tomorrowPublished(known, now time.Time) bool {
	return !known.Before(midnight(now.In(s.cfg.Location)).AddDate(0, 0, 2))
}

// ForecastHours is the forecast reach in use, in hours.
func (s *Service) ForecastHours() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fcHours <= 0 {
		return DefaultForecastHours
	}
	return s.fcHours
}

// SpotKnownUntil is the end of the last published spot price.
func (s *Service) SpotKnownUntil() (time.Time, error) { return s.store.LatestSpotEnd(s.Area()) }

// ForecastUntil is the end of the last cached Carnot forecast hour.
func (s *Service) ForecastUntil() (time.Time, error) {
	fs, err := s.store.Forecast(s.Area(), time.Now().Add(-time.Hour), time.Now().AddDate(0, 0, 30))
	if err != nil || len(fs) == 0 {
		return time.Time{}, err
	}
	return fs[len(fs)-1].Start.Add(time.Hour), nil
}

func (s *Service) carnot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.carnotKey
}

func (s *Service) carnotCreds() (key, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.carnotKey, s.carnotUser
}

// forecastKind is the price_fetch_log kind recording Carnot fetches for one
// area. The plain "forecast" kind records every Carnot fetch; this one
// decides when the chosen area is due and what the prices page shows, so
// a fetch for the other area never delays or stands in for a switch.
func forecastKind(area string) string { return "forecast:" + area }

// logForecast records a Carnot fetch under both kinds.
func (s *Service) logForecast(area string, at time.Time, rows int, fetchErr error) error {
	if err := s.store.LogFetch("forecast", at, rows, fetchErr); err != nil {
		return err
	}
	return s.store.LogFetch(forecastKind(area), at, rows, fetchErr)
}

// CheckCarnot verifies key by fetching the forecast (which is then cached).
func (s *Service) CheckCarnot(key, user string) error {
	area := s.Area()
	now := time.Now()
	fs, err := s.fetchForecastList(key, user, area)
	if err == nil {
		fs, err = s.unpublished(area, fs)
	}
	if err == nil {
		err = s.store.SaveForecast(area, fs, now)
	}
	_ = s.logForecast(area, now, len(fs), err)
	return err
}

// unpublished drops the forecast hours that already have a published spot
// price: Energi Data Service's price replaces Carnot's for good, so a later
// forecast fetch must not bring a prediction back for a known hour.
func (s *Service) unpublished(area string, fs []SpotForecast) ([]SpotForecast, error) {
	known, err := s.store.LatestSpotEnd(area)
	if err != nil || known.IsZero() {
		return fs, err
	}
	out := fs[:0:0]
	for _, f := range fs {
		if !f.Start.Before(known) {
			out = append(out, f)
		}
	}
	return out, nil
}

// Carnot predictions are refreshed this often (they're updated a few times a day).
const forecastRefresh = 3 * time.Hour

// ErrFresh is returned by the Fetch functions when the cache is still
// fresh and force is false; nothing was fetched.
var ErrFresh = errors.New("cache is fresh")

// ErrCarnotNotConfigured is returned by FetchCarnot without an API key.
//
//nolint:staticcheck // ST1005 wants a lowercase first letter, but Carnot is a proper noun.
var ErrCarnotNotConfigured = errors.New("Carnot API key not set; enter it on the page under Connections")

// FetchCarnot fetches and caches Carnot's spot price forecast for the
// chosen area. Without force it does nothing if that area's cache is fresh
// (3 h) or its last attempt was less than 30 min ago. Both are tracked per
// area, so switching area fetches the new one at once. It keeps fetching
// once tomorrow's prices are published: the planner ignores the forecast
// then (see Prices), but the iOS Prices tab shows the days after.
func (s *Service) FetchCarnot(force bool) error {
	key, user := s.carnotCreds()
	if key == "" {
		return ErrCarnotNotConfigured
	}
	now := time.Now()
	area := s.Area()
	attempt, success, err := s.store.LastFetch(forecastKind(area))
	if err != nil {
		return err
	}
	// An area with no forecast cached is due once its retry delay is over,
	// even if its last success is under 3 h old.
	fs, err := s.store.Forecast(area, now.Add(-time.Hour), now.AddDate(0, 0, 30))
	if err != nil {
		return err
	}
	if !force && ((len(fs) > 0 && now.Sub(success) < forecastRefresh) || now.Sub(attempt) < 30*time.Minute) {
		return fmt.Errorf("%w: Carnot fetched %s, last attempt %s", ErrFresh, success.Local().Format("Mon 15:04"), attempt.Local().Format("Mon 15:04"))
	}
	fs, err = s.fetchForecastList(key, user, area)
	if err == nil {
		fs, err = s.unpublished(area, fs)
	}
	if err == nil {
		err = s.store.SaveForecast(area, fs, now)
	}
	if logErr := s.logForecast(area, now, len(fs), err); logErr != nil {
		return logErr
	}
	if err == nil {
		log.Printf("prices: cached %d Carnot %s forecast hours", len(fs), area)
	}
	return err
}

// ErrNoGridTariff is returned by FetchTariffs when no tariff of the chosen
// grid operator is valid now, so prices lack the net tariff. It is a real
// failure (shown on the Health card), not a skip.
var ErrNoGridTariff = errors.New("no net tariff")

// tariffKind is the price_fetch_log kind recording fetches for one grid
// operator. The plain "tariff" kind records every tariff fetch (what the
// prices page shows); this one decides when the chosen operator is due.
func tariffKind(gln string) string { return "tariff:" + gln }

// Tariffs change a few times a year: refresh daily, retry failures after
// 5 min. A fetch that found no grid tariff valid now is retried after 3 h,
// so a wrong charge code costs 8 fetches a day, not one per job run.
const (
	tariffRefresh      = 24 * time.Hour
	tariffRetry        = 5 * time.Minute
	tariffMissingRetry = 3 * time.Hour
)

// FetchTariffs fetches and caches the chosen grid operator's tariff and the
// system tariffs. Without force it fetches when the operator's last
// successful fetch is a day old, or 3 h old and no tariff of the operator is
// valid now (a newly chosen operator has none), and retries failures after
// 5 min. While no tariff of the operator is valid now it returns
// ErrNoGridTariff, whether it fetched or not.
func (s *Service) FetchTariffs(force bool) error {
	now := time.Now()
	op := s.GridOperator()
	kind := tariffKind(op.GLN)
	if !force {
		// Per operator, so another operator's recent attempt never delays a
		// switch.
		attempt, success, err := s.store.LastFetch(kind)
		if err != nil {
			return err
		}
		covered, err := s.store.CoversGridTariff(op.GLN, now)
		if err != nil {
			return err
		}
		if covered && now.Sub(success) < tariffRefresh {
			return fmt.Errorf("%w: tariffs fetched %s", ErrFresh, success.Local().Format("Mon 15:04"))
		}
		if !covered && now.Sub(success) < tariffMissingRetry {
			return noGridTariff(op, success)
		}
		if now.Sub(attempt) < tariffRetry {
			return fmt.Errorf("%w: tariffs tried %s, retrying after 5 min", ErrFresh, attempt.Local().Format("15:04"))
		}
	}
	// The feed-in codes ride along in the same fetch: one request, and the
	// price calculation separates the lines by code membership.
	codes := append([]string{}, op.ChargeCodes...)
	codes = append(codes, op.FeedInCodes...)
	grid, err := s.fetchTariffList(map[string][]string{
		"GLN_Number":     {op.GLN},
		"ChargeType":     {"D03"},
		"ChargeTypeCode": codes,
	}, s.cfg.Location)
	var sys []Tariff
	if err == nil {
		sys, err = s.fetchTariffList(map[string][]string{
			"GLN_Number": {EnerginetGLN},
			"Note":       SystemTariffNotes,
		}, s.cfg.Location)
	}
	all := append(grid, sys...)
	if err == nil {
		err = s.store.SaveTariffs(all, now)
	}
	if logErr := s.store.LogFetch("tariff", now, len(all), err); logErr != nil {
		return logErr
	}
	if logErr := s.store.LogFetch(kind, now, len(grid), err); logErr != nil {
		return logErr
	}
	if err != nil {
		return err
	}
	log.Printf("prices: cached %d tariff entries (%d %s, %d system)", len(all), len(grid), op.Name, len(sys))
	covered, err := s.store.CoversGridTariff(op.GLN, now)
	if err != nil {
		return err
	}
	if !covered {
		return noGridTariff(op, now)
	}
	return nil
}

func noGridTariff(op GridOperator, fetched time.Time) error {
	return fmt.Errorf("%w from %s (GLN %s, codes %s): the fetch at %s found none valid now, so prices lack the net tariff; fetching again 3 h after it",
		ErrNoGridTariff, op.Name, op.GLN, strings.Join(op.ChargeCodes, ", "), fetched.Local().Format("Mon 15:04"))
}

// FetchSpot fetches and caches yesterday's to tomorrow's spot prices.
// Without force it only calls the API when tomorrow's prices are due but
// missing (retrying every 15 min).
func (s *Service) FetchSpot(force bool) error {
	loc := s.cfg.Location
	now := time.Now().In(loc)
	today := midnight(now)

	// Tomorrow's prices are published around 13:00 Danish time.
	want := today.AddDate(0, 0, 1)
	if now.Hour() >= 13 {
		want = today.AddDate(0, 0, 2)
	}
	area := s.Area()
	have, err := s.store.LatestSpotEnd(area)
	if err != nil {
		return err
	}
	attempt, _, err := s.store.LastFetch("spot")
	if err != nil {
		return err
	}
	if !force && !have.Before(want) {
		return fmt.Errorf("%w: spot prices known until %s", ErrFresh, have.In(loc).Format("Mon 15:04"))
	}
	// A newly chosen area has nothing cached (have is zero): fetch it now
	// instead of waiting out the retry delay of the other area's attempt.
	if !force && !have.IsZero() && now.Sub(attempt) < 15*time.Minute {
		return fmt.Errorf("%w: spot prices tried %s, retrying after 15 min", ErrFresh, attempt.In(loc).Format("15:04"))
	}

	ps, err := s.fetchSpotList(area, today.AddDate(0, 0, -1), today.AddDate(0, 0, 2))
	if err == nil {
		err = s.store.SaveSpot(area, ps, now)
	}
	if logErr := s.store.LogFetch("spot", now, len(ps), err); logErr != nil {
		return logErr
	}
	if err == nil {
		log.Printf("prices: cached %d %s spot prices", len(ps), area)
	}
	return err
}

// BackfillSpot fetches published spot prices for past local days in
// [from, before) that have none cached, in one request. It is used by the
// savings page, which needs the prices that applied at the time.
func (s *Service) BackfillSpot(from, before time.Time) (int, error) {
	loc := s.cfg.Location
	area := s.Area()
	var first, last time.Time
	for d := midnight(from.In(loc)); d.Before(before); d = d.AddDate(0, 0, 1) {
		ps, err := s.store.Spot(area, d, d.AddDate(0, 0, 1))
		if err != nil {
			return 0, err
		}
		if len(ps) > 0 {
			continue
		}
		if first.IsZero() {
			first = d
		}
		last = d
	}
	if first.IsZero() {
		return 0, nil
	}
	ps, err := s.fetchSpotList(area, first, last.AddDate(0, 0, 1))
	if err == nil {
		err = s.store.SaveSpot(area, ps, time.Now())
	}
	if err != nil {
		return 0, fmt.Errorf("backfill spot prices %s–%s: %w", first.Format("2006-01-02"), last.Format("2006-01-02"), err)
	}
	return len(ps), nil
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// Price is the full consumer price for one interval. All components are
// DKK/kWh excl. VAT; Total is incl. VAT.
type Price struct {
	Start, End time.Time
	Spot       float64
	Grid       float64 // grid company tariff (the chosen GridOperator)
	FeedIn     float64 // grid company feed-in tariff, subtracted from Spot when exporting
	System     float64 // Elafgift + Systemtarif + Transmissions nettarif
	Markup     float64
	VAT        float64
	Total      float64
	Complete   bool // all tariffs were found
	NoGrid     bool // no tariff of the chosen grid operator: Grid is 0, Total too low
	Forecast   bool // spot is a Carnot prediction, not the published price
}

func valid(t Tariff, at time.Time) bool {
	return !at.Before(t.ValidFrom) && (t.ValidTo.IsZero() || at.Before(t.ValidTo))
}

// Prices calculates total prices for intervals starting in [from, to):
// published spot prices where they exist, after that Carnot's forecast
// (split into 15 min intervals) with the same tariffs, afgifter and moms, for
// ForecastHours past the last published price. A published price always
// wins: the forecast only starts where Energi Data Service's prices end, and
// is not used at all once tomorrow's prices are published.
func (s *Service) Prices(from, to time.Time) ([]Price, error) {
	return s.prices(from, to, false)
}

// prices is Prices; allForecast lifts the planner's limits on Carnot's
// forecast (ForecastHours, and none once tomorrow is published) so the
// Prices tab can show every cached forecast hour. Published prices still win.
func (s *Service) prices(from, to time.Time, allForecast bool) ([]Price, error) {
	area := s.Area()
	spot, err := s.store.Spot(area, from, to)
	if err != nil {
		return nil, err
	}
	tariffs, err := s.store.Tariffs(from, to)
	if err != nil {
		return nil, err
	}
	gln := s.GridOperator()
	out := make([]Price, 0, len(spot))
	for _, sp := range spot {
		out = append(out, s.price(sp.Start, sp.Resolution, sp.DKKPerMWh, false, gln, tariffs))
	}

	// Forecast only after the last published price.
	known, err := s.store.LatestSpotEnd(area)
	if err != nil {
		return nil, err
	}
	fcFrom := from
	if known.After(fcFrom) {
		fcFrom = known
	}
	// Carnot only stands in for tomorrow's prices until they are published
	// (around 13:00); after that the plan ends where the published prices do.
	if !allForecast && s.tomorrowPublished(known, time.Now()) {
		return out, nil
	}
	// The forecast reaches ForecastHours past the last published price
	// (past now when nothing is published).
	base := known
	if base.IsZero() {
		base = time.Now()
	}
	fcTo := base.Add(time.Duration(s.ForecastHours()) * time.Hour)
	if allForecast || to.Before(fcTo) {
		fcTo = to
	}
	if fcFrom.Before(fcTo) && s.carnot() != "" {
		fs, err := s.store.Forecast(area, fcFrom.Truncate(time.Hour), fcTo)
		if err != nil {
			return nil, err
		}
		const q = 15 * time.Minute
		for _, f := range fs {
			for t := f.Start; t.Before(f.Start.Add(time.Hour)); t = t.Add(q) {
				if !t.Before(fcFrom) && t.Before(fcTo) {
					out = append(out, s.price(t, q, f.DKKPerMWh, true, gln, tariffs))
				}
			}
		}
	}
	return out, nil
}

// price builds one interval's price. The operator is read once per Prices
// call so a concurrent SetGridOperator cannot mix two operators in one
// series; the cache may hold several operators' tariffs, only op's are used.
func (s *Service) price(start time.Time, res time.Duration, dkkPerMWh float64, forecast bool, op GridOperator, tariffs []Tariff) Price {
	local := start.In(s.cfg.Location)
	h := local.Hour()
	p := Price{Start: local, End: local.Add(res), Spot: dkkPerMWh / 1000, Markup: s.cfg.SupplierMarkup, Forecast: forecast}

	gridGLN := op.GLN
	feedIn := make(map[string]bool, len(op.FeedInCodes))
	for _, c := range op.FeedInCodes {
		feedIn[c] = true
	}
	hasGrid := false
	sysSeen := map[string]bool{}
	for _, t := range tariffs {
		if !valid(t, local) {
			continue
		}
		switch {
		case t.GLN == gridGLN && feedIn[t.ChargeTypeCode]:
			// The feed-in tariff is the operator's charge on exported
			// energy: summed separately and subtracted from the spot price
			// by the sell-price users, never added to the buy price.
			p.FeedIn += t.Prices[h]
		case t.GLN == gridGLN:
			// Tariff + rebate lines valid at the same time are summed.
			p.Grid += t.Prices[h]
			hasGrid = true
		case t.GLN == EnerginetGLN && !sysSeen[t.Note]:
			p.System += t.Prices[h]
			sysSeen[t.Note] = true
		}
	}
	p.NoGrid = !hasGrid
	p.Complete = hasGrid && len(sysSeen) == len(SystemTariffNotes)
	ex := p.Spot + p.Grid + p.System + p.Markup
	p.VAT = ex * s.cfg.VAT
	p.Total = ex + p.VAT
	return p
}

// ---- view model ----

type PriceBar struct {
	X, W, Y, H float64
	Class      string
	Title      string
}

// Hover is a full-height chart column that shows Text when hovered.
type Hover struct {
	X, W float64
	Text string
}

type Tick struct {
	X     float64
	Label string
}

type DayStats struct {
	Label           string
	Forecast        bool // some of the day is Carnot forecast
	Min, Max, Avg   float64
	MinAt, MaxAt    time.Time
	CheapestHour    time.Time // start of cheapest whole clock hour
	CheapestHourAvg float64
}

// PricePoint is the raw series used by the Recharts price chart.
type PricePoint struct {
	Start, End                time.Time
	Total, Spot, Grid, System float64
	Markup, VAT               float64
	Tier                      string // cheap | mid | dear
	Forecast                  bool
}

type Summary struct {
	Area, GridName  string
	Now             *Price
	Days            []DayStats
	Series          []PricePoint // raw series for the Recharts chart
	TomorrowMissing bool
	Incomplete      bool // some interval lacks a tariff (net or system)
	GridMissing     bool // some interval lacks the grid operator's net tariff

	Bars           []PriceBar
	Hovers         []Hover // full-height hover columns, one per price interval
	Ticks          []Tick
	DayLines       []float64
	NowX           float64
	ZeroY          float64
	ChartW, ChartH float64
	MaxY, MinY     float64

	SpotUpdated, TariffUpdated time.Time
	ForecastUpdated            time.Time // last Carnot fetch; zero = not used
	ForecastFrom               time.Time // first forecast interval shown
	ForecastX                  float64
	LastError                  string
	HasData                    bool
}

const (
	chartW = 720.0
	chartH = 180.0
)

// SummaryOptions widen the summary for the iOS Prices tab.
type SummaryOptions struct {
	Past        bool // start at yesterday's midnight instead of today's
	AllForecast bool // every cached Carnot hour, not only the planner's reach
}

func (s *Service) Summary() (*Summary, error) { return s.SummaryWith(SummaryOptions{}) }

// SummaryWith is Summary over the range the options ask for.
func (s *Service) SummaryWith(o SummaryOptions) (*Summary, error) {
	loc := s.cfg.Location
	now := time.Now().In(loc)
	today := midnight(now)
	start := today
	if o.Past {
		start = today.AddDate(0, 0, -1)
	}
	end := today.AddDate(0, 0, 2)
	switch {
	case o.AllForecast && s.carnot() != "":
		end = today.AddDate(0, 0, 8) // Carnot forecasts 7 days ahead
	case s.carnot() != "":
		end = today.AddDate(0, 0, 3) // forecast reaches further
	}

	ps, err := s.prices(start, end, o.AllForecast)
	if err != nil {
		return nil, err
	}
	// Trim the chart to the data actually available.
	if n := len(ps); n > 0 {
		for _, p := range ps {
			if p.End.After(end) {
				end = p.End
			}
		}
		if last := midnight(ps[n-1].Start).AddDate(0, 0, 1); last.Before(end) {
			end = last
		}
		if end.Before(today.AddDate(0, 0, 2)) {
			end = today.AddDate(0, 0, 2)
		}
	}
	days := int(end.Sub(start).Hours()/24 + 0.5)
	gridName := s.GridOperator().Name
	sum := &Summary{Area: s.Area(), GridName: gridName, ChartW: chartW, ChartH: chartH}
	_, sum.SpotUpdated, _ = s.store.LastFetch("spot")
	_, sum.TariffUpdated, _ = s.store.LastFetch("tariff")
	if e := s.store.LastError("spot"); e != "" {
		sum.LastError = "Spot prices: " + e
	} else if e := s.store.LastError("tariff"); e != "" {
		sum.LastError = "Tariffs: " + e
	} else if e := s.store.LastError(forecastKind(sum.Area)); e != "" && s.carnot() != "" {
		sum.LastError = "Carnot forecast: " + e
	}
	if s.carnot() != "" {
		// The shown area's own fetch, never the other area's.
		_, sum.ForecastUpdated, _ = s.store.LastFetch(forecastKind(sum.Area))
	}
	if len(ps) == 0 {
		return sum, nil
	}
	sum.HasData = true

	// Per-day stats and price tiers (cheapest / middle / most expensive third).
	tier := map[int]string{}
	for i := 0; i < days; i++ {
		dayStart := start.AddDate(0, 0, i)
		dayEnd := dayStart.AddDate(0, 0, 1)
		d := i // the day's offset from today
		if o.Past {
			d--
		}
		var idx []int
		for i, p := range ps {
			if !p.Start.Before(dayStart) && p.Start.Before(dayEnd) {
				idx = append(idx, i)
			}
		}
		if d == 1 && (len(idx) == 0 || ps[idx[0]].Forecast) {
			sum.TomorrowMissing = true // not published yet
		}
		if len(idx) == 0 {
			continue
		}
		label := dayStart.Format("Monday")
		if d >= -1 && d < 2 {
			label = map[int]string{-1: "Yesterday", 0: "Today", 1: "Tomorrow"}[d]
		}
		st := DayStats{Label: label, Min: math.Inf(1), Max: math.Inf(-1)}
		hourSum := map[time.Time]float64{}
		hourN := map[time.Time]int{}
		for _, i := range idx {
			p := ps[i]
			st.Forecast = st.Forecast || p.Forecast
			st.Avg += p.Total
			if p.Total < st.Min {
				st.Min, st.MinAt = p.Total, p.Start
			}
			if p.Total > st.Max {
				st.Max, st.MaxAt = p.Total, p.Start
			}
			hr := p.Start.Truncate(time.Hour)
			hourSum[hr] += p.Total
			hourN[hr]++
		}
		st.Avg /= float64(len(idx))
		st.CheapestHourAvg = math.Inf(1)
		for hr, v := range hourSum {
			if avg := v / float64(hourN[hr]); avg < st.CheapestHourAvg {
				st.CheapestHour, st.CheapestHourAvg = hr, avg
			}
		}
		sum.Days = append(sum.Days, st)

		sorted := append([]int(nil), idx...)
		sort.Slice(sorted, func(a, b int) bool { return ps[sorted[a]].Total < ps[sorted[b]].Total })
		for rank, i := range sorted {
			switch {
			case rank < len(sorted)/3:
				tier[i] = "cheap"
			case rank < 2*len(sorted)/3:
				tier[i] = "mid"
			default:
				tier[i] = "dear"
			}
		}
	}

	maxY, minY := 0.5, 0.0
	for i := range ps {
		p := &ps[i]
		maxY = math.Max(maxY, p.Total)
		minY = math.Min(minY, p.Total)
		if !p.Complete {
			sum.Incomplete = true
		}
		if p.NoGrid {
			sum.GridMissing = true
		}
		if !now.Before(p.Start) && now.Before(p.End) {
			sum.Now = p
		}
	}
	span := end.Sub(start).Seconds()
	xOf := func(t time.Time) float64 { return t.Sub(start).Seconds() / span * chartW }
	yOf := func(v float64) float64 { return (maxY - v) / (maxY - minY) * chartH }
	sum.ZeroY = yOf(0)
	for i, p := range ps {
		y0, y1 := yOf(0), yOf(p.Total)
		top, h := math.Min(y0, y1), math.Abs(y1-y0)
		w := xOf(p.End) - xOf(p.Start)
		kind := ""
		if p.Forecast {
			kind = " (Carnot forecast)"
			if sum.ForecastFrom.IsZero() {
				sum.ForecastFrom, sum.ForecastX = p.Start, xOf(p.Start)
			}
		}
		tip := fmt.Sprintf("%s–%s%s\n%.2f kr/kWh\nSpot %.3f · %s %.3f\nAfgifter %.3f · Moms %.3f",
			p.Start.Format("Mon 15:04"), p.End.Format("15:04"), kind, p.Total,
			p.Spot, gridName, p.Grid, p.System, p.VAT)
		if p.Markup != 0 {
			tip += fmt.Sprintf(" · Markup %.3f", p.Markup)
		}
		class := tier[i]
		if p.Forecast {
			class += " fc"
		}
		sum.Bars = append(sum.Bars, PriceBar{X: xOf(p.Start), W: w * 0.85, Y: top, H: h, Class: class, Title: tip})
		sum.Hovers = append(sum.Hovers, Hover{X: xOf(p.Start), W: w, Text: tip})
		sum.Series = append(sum.Series, PricePoint{
			Start: p.Start, End: p.End, Total: p.Total, Spot: p.Spot, Grid: p.Grid,
			System: p.System, Markup: p.Markup, VAT: p.VAT, Tier: tier[i], Forecast: p.Forecast,
		})
	}
	hours, step := days*24, 3
	if days > 2 {
		step = 6
	}
	for h := 0; h <= hours; h += step {
		t := start.Add(time.Duration(h) * time.Hour)
		label := t.Format("15")
		if h%24 == 0 && h < hours {
			label = t.Format("Mon")
			if h > 0 {
				sum.DayLines = append(sum.DayLines, xOf(t))
			}
		}
		sum.Ticks = append(sum.Ticks, Tick{X: xOf(t), Label: label})
	}
	sum.NowX = xOf(now)
	sum.MaxY, sum.MinY = maxY, minY
	return sum, nil
}
