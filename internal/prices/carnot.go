package prices

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Carnot (carnot.dk) publishes machine-learning forecasts of the day-ahead
// spot price up to 7 days ahead, hourly, in DKK/MWh. Same endpoint as the
// Home Assistant integration MTrab/energidataservice uses.
const carnotURL = "https://whale-app-dquqw.ondigitalocean.app/openapi/get_predict"

// SpotForecast is a predicted spot price for the hour starting at Start.
type SpotForecast struct {
	Start     time.Time
	DKKPerMWh float64
}

var carnotHTTP = &http.Client{Timeout: 30 * time.Second}

// CarnotForecast fetches the spot price forecast for area (e.g. "DK2").
// username is the e-mail of the Carnot account; the key is tied to it
// (without it the API may answer 401 "Invalid apikey").
func CarnotForecast(apiKey, username, area string) ([]SpotForecast, error) {
	q := url.Values{
		"region":       {strings.ToLower(area)},
		"energysource": {"spotprice"},
		"daysahead":    {"7"},
	}
	req, err := http.NewRequest(http.MethodGet, carnotURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "solar-planner")
	req.Header.Set("apikey", apiKey)
	if username != "" {
		req.Header.Set("username", username)
	}
	resp, err := carnotHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("carnot: HTTP %d: %s", resp.StatusCode, msg)
	}
	var r struct {
		Predictions []struct {
			UTCTime    string   `json:"utctime"`
			Prediction *float64 `json:"prediction"`
		} `json:"predictions"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("carnot: %w", err)
	}
	out := make([]SpotForecast, 0, len(r.Predictions))
	for _, p := range r.Predictions {
		if p.Prediction == nil {
			continue
		}
		t, err := time.Parse(time.RFC3339, p.UTCTime)
		if err != nil {
			return nil, fmt.Errorf("carnot: parse %q: %w", p.UTCTime, err)
		}
		out = append(out, SpotForecast{Start: t.UTC(), DKKPerMWh: *p.Prediction})
	}
	return out, nil
}
