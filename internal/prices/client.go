// Package prices fetches Danish electricity prices from Energi Data Service
// (spot prices + DataHub tariffs), caches them in the database and calculates the
// total consumer price per interval.
//
// Modelled on the approach of the Home Assistant integration
// github.com/MTrab/energidataservice:
//
//	total = (spot + grid company tariff[hour] + Elafgift + Systemtarif
//	         + Transmissions nettarif + supplier markup) * (1 + VAT)
package prices

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const baseURL = "https://api.energidataservice.dk/dataset/"

// GLN numbers / charge codes in the DataHub price list.
const (
	EnerginetGLN = "5790000432752"
	CeriusGLN    = "5790000705184"
)

// CeriusChargeCodes are Cerius' C-customer (household) net tariff and its
// rebate line; entries valid for the same date are summed per hour.
var CeriusChargeCodes = []string{"30TR_C_ET", "30RE_C_ET"}

// SystemTariffNotes are the per-kWh charges set by the state / Energinet.
var SystemTariffNotes = []string{"Elafgift", "Systemtarif", "Transmissions nettarif"}

// SpotPrice is the day-ahead price for the interval starting at Start.
type SpotPrice struct {
	Start      time.Time
	Resolution time.Duration
	DKKPerMWh  float64
	EURPerMWh  float64
}

// Tariff is one DataHub price list entry. Prices[h] is DKK/kWh excl. VAT for
// local hour h. ValidTo is zero when open-ended.
type Tariff struct {
	GLN            string
	ChargeTypeCode string
	Note           string
	ValidFrom      time.Time
	ValidTo        time.Time
	Prices         [24]float64
}

type Client struct {
	http *http.Client

	mu   sync.Mutex
	last time.Time
}

func NewClient() *Client {
	return &Client{http: &http.Client{Timeout: 30 * time.Second}}
}

// minGap spaces out requests. The API reports "totalcalls: 1" /
// "remainingcalls: 0" and answers 429 to a second call within a minute.
const minGap = 61 * time.Second

func (c *Client) get(dataset string, q url.Values, out any) error {
	c.mu.Lock()
	if wait := minGap - time.Since(c.last); wait > 0 {
		time.Sleep(wait)
	}
	c.last = time.Now()
	c.mu.Unlock()

	req, err := http.NewRequest(http.MethodGet, baseURL+dataset+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "solar-planner")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("energidataservice %s: HTTP %d: %s", dataset, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

const edsTimeLayout = "2006-01-02T15:04:05"

func jsonFilter(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Spot fetches day-ahead prices for area with start dates in [from, to)
// (dates are interpreted by the API in Danish time).
func (c *Client) Spot(area string, from, to time.Time) ([]SpotPrice, error) {
	var resp struct {
		Records []struct {
			TimeUTC          string   `json:"TimeUTC"`
			DayAheadPriceDKK *float64 `json:"DayAheadPriceDKK"`
			DayAheadPriceEUR *float64 `json:"DayAheadPriceEUR"`
		} `json:"records"`
	}
	q := url.Values{
		"start":   {from.Format("2006-01-02")},
		"end":     {to.Format("2006-01-02")},
		"filter":  {jsonFilter(map[string][]string{"PriceArea": {area}})},
		"sort":    {"TimeUTC asc"},
		"columns": {"TimeUTC,DayAheadPriceDKK,DayAheadPriceEUR"},
		"limit":   {"0"},
	}
	if err := c.get("DayAheadPrices", q, &resp); err != nil {
		return nil, err
	}
	out := make([]SpotPrice, 0, len(resp.Records))
	for _, r := range resp.Records {
		if r.DayAheadPriceDKK == nil {
			continue
		}
		t, err := time.Parse(edsTimeLayout, r.TimeUTC)
		if err != nil {
			return nil, fmt.Errorf("parse TimeUTC %q: %w", r.TimeUTC, err)
		}
		sp := SpotPrice{Start: t.UTC(), DKKPerMWh: *r.DayAheadPriceDKK, Resolution: 15 * time.Minute}
		if r.DayAheadPriceEUR != nil {
			sp.EURPerMWh = *r.DayAheadPriceEUR
		}
		out = append(out, sp)
	}
	// Derive resolution from spacing (hourly before Oct 2025, 15 min after).
	for i := range out {
		if i+1 < len(out) {
			if d := out[i+1].Start.Sub(out[i].Start); d > 0 && d <= time.Hour {
				out[i].Resolution = d
			}
		} else if i > 0 {
			out[i].Resolution = out[i-1].Resolution
		}
	}
	return out, nil
}

// Tariffs fetches DataHub price list entries matching filter. ValidFrom/To
// are in Danish local time and are parsed in loc.
func (c *Client) Tariffs(filter map[string][]string, loc *time.Location) ([]Tariff, error) {
	var resp struct {
		Records []map[string]any `json:"records"`
	}
	q := url.Values{
		"filter": {jsonFilter(filter)},
		"sort":   {"ValidFrom desc"},
		"limit":  {"500"},
	}
	if err := c.get("DatahubPricelist", q, &resp); err != nil {
		return nil, err
	}
	var out []Tariff
	for _, r := range resp.Records {
		t := Tariff{
			GLN:            fmt.Sprint(r["GLN_Number"]),
			ChargeTypeCode: fmt.Sprint(r["ChargeTypeCode"]),
			Note:           fmt.Sprint(r["Note"]),
		}
		vf, _ := r["ValidFrom"].(string)
		from, err := time.ParseInLocation(edsTimeLayout, vf, loc)
		if err != nil {
			return nil, fmt.Errorf("parse ValidFrom %q: %w", vf, err)
		}
		t.ValidFrom = from
		if vt, ok := r["ValidTo"].(string); ok && vt != "" {
			if t.ValidTo, err = time.ParseInLocation(edsTimeLayout, vt, loc); err != nil {
				return nil, fmt.Errorf("parse ValidTo %q: %w", vt, err)
			}
		}
		// Price1..Price24; a missing hour means "same as Price1".
		base, _ := r["Price1"].(float64)
		for h := 0; h < 24; h++ {
			if v, ok := r[fmt.Sprintf("Price%d", h+1)].(float64); ok {
				t.Prices[h] = v
			} else {
				t.Prices[h] = base
			}
		}
		out = append(out, t)
	}
	return out, nil
}
