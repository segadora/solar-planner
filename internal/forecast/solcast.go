// Package forecast fetches Solcast rooftop PV forecasts, stores them in
// the database and summarises them for display.
package forecast

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var solcastBaseURL = "https://api.solcast.com.au"

// maxAttempts bounds retries of a request that never reached Solcast (DNS or
// connection errors), so a transient blip does not burn a daily API call.
const maxAttempts = 3

// transient reports whether err means the request never reached the server and
// is worth retrying: DNS failures and non-timeout network errors.
func transient(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && !netErr.Timeout()
}

// do sends the request, retrying transient network errors with a short backoff.
func (c *SolcastClient) do(req *http.Request) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := c.http.Do(req)
		if err == nil {
			return resp, nil
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		if attempt >= maxAttempts || !transient(err) {
			return nil, err
		}
		time.Sleep(time.Duration(attempt) * time.Second)
	}
}

// Period is one 30-minute forecast interval. Power values are average kW
// over the interval ending at PeriodEnd.
type Period struct {
	PeriodEnd    time.Time
	PVEstimate   float64 // P50
	PVEstimate10 float64 // P10 (pessimistic)
	PVEstimate90 float64 // P90 (optimistic)
}

type Site struct {
	ResourceID string  `json:"resource_id"`
	Name       string  `json:"name"`
	Capacity   float64 `json:"capacity"`
}

// ErrRateLimited wraps an HTTP 429 from Solcast: the account's daily quota is
// used up (possibly by another client on the same key) until UTC midnight.
var ErrRateLimited = errors.New("solcast rate limited")

type SolcastClient struct {
	apiKey string
	http   *http.Client
}

func NewSolcastClient(apiKey string) *SolcastClient {
	return &SolcastClient{apiKey: apiKey, http: &http.Client{Timeout: 30 * time.Second}}
}

func (c *SolcastClient) get(path string, q url.Values, out any) error {
	req, err := http.NewRequest(http.MethodGet, solcastBaseURL+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("%w: solcast %s: HTTP %d: %s", ErrRateLimited, path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("solcast %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

// Sites lists the rooftop sites on the account. This call does not count
// against the hobbyist daily request limit.
func (c *SolcastClient) Sites() ([]Site, error) {
	var resp struct {
		Sites []Site `json:"sites"`
	}
	if err := c.get("/rooftop_sites", url.Values{"format": {"json"}}, &resp); err != nil {
		return nil, err
	}
	return resp.Sites, nil
}

// Forecast fetches the forecast for a rooftop site. Each call counts against
// the daily limit (10/day on a hobbyist account).
func (c *SolcastClient) Forecast(resourceID string, hours int) ([]Period, error) {
	var resp struct {
		Forecasts []struct {
			PeriodEnd    string  `json:"period_end"`
			PVEstimate   float64 `json:"pv_estimate"`
			PVEstimate10 float64 `json:"pv_estimate10"`
			PVEstimate90 float64 `json:"pv_estimate90"`
		} `json:"forecasts"`
	}
	q := url.Values{"format": {"json"}, "hours": {fmt.Sprint(hours)}}
	if err := c.get("/rooftop_sites/"+url.PathEscape(resourceID)+"/forecasts", q, &resp); err != nil {
		return nil, err
	}
	out := make([]Period, 0, len(resp.Forecasts))
	for _, f := range resp.Forecasts {
		t, err := time.Parse(time.RFC3339, f.PeriodEnd)
		if err != nil {
			return nil, fmt.Errorf("parse period_end %q: %w", f.PeriodEnd, err)
		}
		out = append(out, Period{t.UTC(), f.PVEstimate, f.PVEstimate10, f.PVEstimate90})
	}
	return out, nil
}

// SetSolcastBaseURL points the Solcast client at another server (tests) and
// returns a function that restores the previous address.
func SetSolcastBaseURL(u string) (restore func()) {
	old := solcastBaseURL
	solcastBaseURL = u
	return func() { solcastBaseURL = old }
}
