package forecast

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"
)

const period = 30 * time.Minute

// ActualFetcher returns measured PV production for complete 30 min periods
// ending in (from, to]. Wired to the local recorder's history in the app.
type ActualFetcher func(from, to time.Time) ([]Actual, error)

type Config struct {
	APIKey     string
	ResourceID string        // empty = first rooftop site on the account
	Refresh    time.Duration // minimum time between Solcast API calls
	DailyLimit int           // max Solcast API calls per UTC day (hobbyist limit is 10)
	Hours      int           // forecast horizon requested
	Location   *time.Location

	Actuals         ActualFetcher // nil = no actuals
	ActualsBackfill time.Duration // how far back to go on first sync
}

type Service struct {
	cfg    Config
	client *SolcastClient
	store  *Store

	mu       sync.Mutex
	site     Site
	resolved bool
}

func NewService(cfg Config, store *Store) *Service {
	return &Service{cfg: cfg, client: NewSolcastClient(cfg.APIKey), store: store}
}

// ErrNotConfigured is returned while no Solcast API key is set.
var ErrNotConfigured = errors.New("solcast API key not set")

// Configure switches API key / rooftop site at runtime (from the settings
// page). The next fetch-solcast run uses it.
func (s *Service) Configure(apiKey, resourceID string) {
	s.mu.Lock()
	changed := apiKey != s.cfg.APIKey || resourceID != s.cfg.ResourceID
	s.cfg.APIKey, s.cfg.ResourceID = apiKey, resourceID
	if changed {
		s.client = NewSolcastClient(apiKey)
		s.site, s.resolved = Site{}, false
	}
	s.mu.Unlock()
}

func (s *Service) Store() *Store { return s.store }

// Check verifies the API key and rooftop site (the site list call is free).
func (s *Service) Check() error {
	s.mu.Lock()
	key, id, c := s.cfg.APIKey, s.cfg.ResourceID, s.client
	s.mu.Unlock()
	if key == "" {
		return ErrNotConfigured
	}
	sites, err := c.Sites()
	if err != nil {
		return err
	}
	var ids []string
	for _, site := range sites {
		if id == "" || site.ResourceID == id {
			return nil
		}
		ids = append(ids, site.ResourceID)
	}
	return fmt.Errorf("rooftop site %q not found; this key has: %s", id, strings.Join(ids, ", "))
}

// Configured reports whether an API key is set.
func (s *Service) Configured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.APIKey != ""
}

// ResourceID returns the rooftop site in use ("" if unknown).
func (s *Service) ResourceID() string {
	site, _ := s.resolveSite()
	return site.ResourceID
}

func (s *Service) solcast() (*SolcastClient, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client, KeyID(s.cfg.APIKey)
}

// KeyID identifies an API key in fetch_log without storing the key: the
// first 8 bytes of its SHA-256, hex encoded.
func KeyID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:8])
}

func (s *Service) resolveSite() (Site, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.APIKey == "" {
		return Site{ResourceID: s.cfg.ResourceID}, ErrNotConfigured
	}
	if s.resolved {
		return s.site, nil
	}
	sites, err := s.client.Sites() // free, not counted against the daily limit
	if err != nil {
		if s.cfg.ResourceID != "" {
			// Can still fetch forecasts without the site metadata.
			return Site{ResourceID: s.cfg.ResourceID}, nil
		}
		return Site{}, err
	}
	for _, site := range sites {
		if s.cfg.ResourceID == "" || site.ResourceID == s.cfg.ResourceID {
			s.site, s.resolved = site, true
			return site, nil
		}
	}
	return Site{}, fmt.Errorf("solcast rooftop site %q not found", s.cfg.ResourceID)
}

// ErrFresh is returned by FetchSolcast when the last call is too recent
// (or the daily limit is reached) and force is false; nothing was fetched.
var ErrFresh = errors.New("cache is fresh")

// refreshGrace is how much earlier than Refresh a call is still allowed. The
// job runs at fixed hours exactly Refresh (3 h) apart, so start-up jitter must
// not make a scheduled run look a few seconds too early and skip a whole slot.
const refreshGrace = 5 * time.Minute

// callDue returns nil when a Solcast call is allowed now, else an ErrFresh
// error saying why not. last is the previous attempt (zero if none), used
// the attempts since UTC midnight and limited the latest HTTP 429 for the
// current key since UTC midnight (zero if none). force skips the Refresh wait, never the daily limit
// and never a 429: Solcast's quota is per key and resets at UTC midnight, so
// another call that day only fails again.
func callDue(now, last time.Time, used int, limited time.Time, refresh time.Duration, limit int, force bool) error {
	if !limited.IsZero() {
		next := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		return fmt.Errorf("%w: Solcast's daily limit was used up (HTTP 429 at %s), next call after %s", ErrFresh, limited.Local().Format("Mon 15:04"), next.Local().Format("Mon 15:04"))
	}
	if !force && now.Sub(last) < refresh-refreshGrace {
		return fmt.Errorf("%w: last Solcast call %s, refresh every %s", ErrFresh, last.Local().Format("Mon 15:04"), refresh)
	}
	if used >= limit {
		return fmt.Errorf("%w: daily limit reached (%d/%d Solcast calls today, UTC)", ErrFresh, used, limit)
	}
	return nil
}

// FetchSolcast fetches and caches the PV forecast. Without force it waits
// Config.Refresh between calls. The daily call limit is always respected.
func (s *Service) FetchSolcast(force bool) error {
	site, err := s.resolveSite()
	if err != nil {
		return err // ErrNotConfigured until a key is entered
	}
	now := time.Now()
	last, err := s.store.LastAttempt(site.ResourceID)
	if err != nil {
		return err
	}
	midnight := now.UTC().Truncate(24 * time.Hour)
	used, err := s.store.AttemptsSince(midnight)
	if err != nil {
		return err
	}
	client, keyID := s.solcast()
	limited, err := s.store.RateLimitedSince(midnight, keyID)
	if err != nil {
		return err
	}
	if err := callDue(now, last, used, limited, s.cfg.Refresh, s.cfg.DailyLimit, force); err != nil {
		return err
	}

	periods, fetchErr := client.Forecast(site.ResourceID, s.cfg.Hours)
	if fetchErr == nil {
		fetchErr = s.store.SavePeriods(site.ResourceID, periods, now)
	}
	if err := s.store.LogFetch(site.ResourceID, keyID, now, len(periods), fetchErr); err != nil {
		return err
	}
	if fetchErr != nil {
		return fetchErr
	}
	log.Printf("solcast: stored %d periods for %s (%d/%d calls today)", len(periods), site.ResourceID, used+1, s.cfg.DailyLimit)
	return nil
}

// SyncActuals copies measured PV from the local recorder into the database, from the
// latest stored period (or ActualsBackfill back) until now.
func (s *Service) SyncActuals() error {
	return s.SyncActualsSince(time.Time{})
}

// SyncActualsSince is SyncActuals with an explicit lower bound: a non-zero
// since replaces the latest-row/ActualsBackfill start, so aggregator -since
// can rebuild the stored PV actuals over an imported range. Zero keeps
// today's behaviour. The window still ends now, truncated to the 30-minute
// period inside the reader.
func (s *Service) SyncActualsSince(since time.Time) error {
	if s.cfg.Actuals == nil {
		return nil
	}
	now := time.Now()
	latest, err := s.store.LatestActual()
	if err != nil {
		return err
	}
	from := now.Add(-s.cfg.ActualsBackfill)
	if !latest.IsZero() {
		from = latest.Add(-time.Hour) // re-read the last hour in case it was incomplete
	}
	if !since.IsZero() {
		from = since
	}
	from = from.UTC().Truncate(period)

	actuals, err := s.cfg.Actuals(from, now)
	if err != nil {
		return err
	}
	if err := s.store.SaveActuals(actuals, now); err != nil {
		return err
	}
	log.Printf("actuals: stored %d PV periods since %s", len(actuals), from.Local().Format("Mon 15:04"))
	return nil
}

// ---- view model ----

type DayRow struct {
	Label             string
	IsToday, IsFuture bool

	HasForecast       bool
	KWh, KWh10, KWh90 float64 // forecast, whole day

	HasActual bool
	ActualKWh float64

	// Comparison over the periods that have both a forecast and an actual.
	HasCompare           bool
	CompareFc, CompareAc float64
	DiffPct              float64
}

// SolarPoint is the raw series used by the Recharts solar chart.
type SolarPoint struct {
	Start, End  time.Time
	P50         float64
	P10         float64
	P90         float64
	Actual      float64
	HasActual   bool
	HasForecast bool
}

type Summary struct {
	SiteName  string
	Capacity  float64
	Today     DayRow
	Remaining float64 // kWh forecast left today
	NowKW     float64

	Days []DayRow

	Series     []SolarPoint // raw series for the Recharts chart

	NotConfigured bool // no Solcast API key: only actuals are shown
	LastUpdated   time.Time
	LastError     string
	HasData       bool
	HasActuals    bool
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

const (
	pastDays   = 7
	futureDays = 7
)

// Summary builds the data shown on the web page from the database.
func (s *Service) Summary() (*Summary, error) {
	site, err := s.resolveSite()
	notConfigured := errors.Is(err, ErrNotConfigured)
	if err != nil && !notConfigured {
		return nil, err
	}
	loc := s.cfg.Location
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	sum := &Summary{SiteName: site.Name, Capacity: site.Capacity, NotConfigured: notConfigured}
	sum.LastUpdated, _ = s.store.LastSuccess(site.ResourceID)
	sum.LastError, _ = s.store.LastError(site.ResourceID)

	rangeFrom := today.AddDate(0, 0, -pastDays)
	rangeTo := today.AddDate(0, 0, futureDays)
	fcAll, err := s.store.Periods(site.ResourceID, rangeFrom, rangeTo)
	if err != nil {
		return nil, err
	}
	acAll, err := s.store.Actuals(rangeFrom, rangeTo)
	if err != nil {
		return nil, err
	}
	fcBy := map[int64]Period{}
	for _, p := range fcAll {
		fcBy[p.PeriodEnd.Unix()] = p
	}
	acBy := map[int64]float64{}
	for _, a := range acAll {
		acBy[a.PeriodEnd.Unix()] = a.KW
	}

	// Daily rows: newest future at the bottom, oldest past at the top.
	for d := -pastDays; d < futureDays; d++ {
		start := today.AddDate(0, 0, d)
		end := start.AddDate(0, 0, 1)
		row := DayRow{Label: start.Format("Mon 2 Jan"), IsToday: d == 0, IsFuture: d > 0}
		switch d {
		case -1:
			row.Label = "Yesterday"
		case 0:
			row.Label = "Today"
		case 1:
			row.Label = "Tomorrow"
		}
		for t := start.Add(period); !t.After(end); t = t.Add(period) {
			fc, hasFc := fcBy[t.Unix()]
			ac, hasAc := acBy[t.Unix()]
			if hasFc {
				row.HasForecast = true
				row.KWh += fc.PVEstimate * 0.5
				row.KWh10 += fc.PVEstimate10 * 0.5
				row.KWh90 += fc.PVEstimate90 * 0.5
			}
			if hasAc {
				row.HasActual = true
				row.ActualKWh += ac * 0.5
			}
			if hasFc && hasAc {
				row.HasCompare = true
				row.CompareFc += fc.PVEstimate * 0.5
				row.CompareAc += ac * 0.5
			}
		}
		if !row.HasForecast && !row.HasActual {
			continue
		}
		if row.HasCompare && row.CompareFc > 0.05 {
			row.DiffPct = math.Round((row.CompareAc - row.CompareFc) / row.CompareFc * 100)
		} else {
			row.HasCompare = false
		}
		row.KWh, row.KWh10, row.KWh90 = round1(row.KWh), round1(row.KWh10), round1(row.KWh90)
		row.ActualKWh = round1(row.ActualKWh)
		row.CompareFc, row.CompareAc = round1(row.CompareFc), round1(row.CompareAc)
		sum.Days = append(sum.Days, row)
		sum.HasData = sum.HasData || row.HasForecast
		sum.HasActuals = sum.HasActuals || row.HasActual
		if d == 0 {
			sum.Today = row
		}
	}

	tomorrow := today.AddDate(0, 0, 1)
	for _, p := range fcAll {
		if p.PeriodEnd.After(now) && !p.PeriodEnd.After(tomorrow) {
			sum.Remaining += p.PVEstimate * 0.5
		}
		if p.PeriodEnd.After(now) && !p.PeriodEnd.Add(-period).After(now) {
			sum.NowKW = p.PVEstimate
		}
	}
	sum.Remaining = round1(sum.Remaining)

	// The series for the Recharts chart: yesterday, today and tomorrow in
	// 30 min steps.
	chartFrom := today.AddDate(0, 0, -1)
	chartTo := today.AddDate(0, 0, 2)
	for t := chartFrom.Add(period); !t.After(chartTo); t = t.Add(period) {
		start := t.Add(-period)
		p, hasF := fcBy[t.Unix()]
		a, hasA := acBy[t.Unix()]
		if hasF || hasA {
			pt := SolarPoint{Start: start, End: t, HasActual: hasA, HasForecast: hasF}
			if hasF {
				pt.P50, pt.P10, pt.P90 = p.PVEstimate, p.PVEstimate10, p.PVEstimate90
			}
			if hasA {
				pt.Actual = a
			}
			sum.Series = append(sum.Series, pt)
		}
	}
	return sum, nil
}
