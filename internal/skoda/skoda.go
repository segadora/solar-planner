// Package skoda reads a Skoda's charging state from the official MyŠkoda Public
// API (https://public.api.connect.skoda-auto.cz/docs), for personal use with a
// key made in the MyŠkoda app. The package only reads.
package skoda

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const apiURL = "https://public.api.connect.skoda-auto.cz"

var (
	// ErrKeyExpired is a key past its date; only a new one helps.
	ErrKeyExpired = errors.New("the Skoda API key has expired: make a new one in the MyŠkoda app")
	// ErrKeyRefused is a key that is wrong, deleted, or not for this car.
	ErrKeyRefused = errors.New("skoda refuses the API key for this car: check the key, the VIN and that the key covers the car")
)

// RateError is an answer to too many requests: 20 an hour for each car, shared
// by everything that reads it.
type RateError struct{ RetryAfter time.Duration } // 0 when Skoda doesn't say

func (e *RateError) Error() string {
	return "too many requests for this car at Skoda (all tools that read it count)"
}

// Status is the car's charging state.
type Status struct {
	SOC        *float64  // state of charge, %; nil when Skoda has none
	SOCAt      time.Time // when the car sent it; zero when unknown
	MaxSOC     float64   // the charge limit set in the car, %; 0 when unknown
	KeyExpires time.Time // zero when unknown
}

// Client reads cars with one API key.
type Client struct {
	Base string
	key  string
	http *http.Client
}

// New returns a client for an API key.
func New(key string) *Client {
	return &Client{Base: apiURL, key: key, http: &http.Client{
		Timeout: 30 * time.Second,
		// Go would hand the key on to wherever a redirect leads.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func percent(v *float64) *float64 {
	if v == nil || *v < 0 || *v > 100 {
		return nil
	}
	return v
}

// Status asks for the charging part only. Its errors hold neither key nor VIN.
func (c *Client) Status(ctx context.Context, vin string) (Status, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/v1/vehicles/"+url.PathEscape(vin)+"?include=charging", nil)
	if err != nil {
		return Status{}, errors.New("the Skoda request can't be made")
	}
	req.Header.Set("X-API-Key", c.key)
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error // its text has the address, with the VIN
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return Status{}, fmt.Errorf("skoda: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Status{}, fmt.Errorf("skoda: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return Status{}, refusal(res, body)
	}
	var v struct {
		Vehicle struct {
			Charging *struct {
				CapturedAt time.Time `json:"carCapturedTimestamp"`
				Status     struct {
					Battery struct {
						SOC *float64 `json:"stateOfChargeInPercent"`
					} `json:"battery"`
				} `json:"status"`
				Settings struct {
					Target *float64 `json:"targetStateOfChargeInPercent"`
				} `json:"settings"`
			} `json:"charging"`
		} `json:"vehicle"`
		Errors []struct {
			Type string `json:"type"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return Status{}, errors.New("skoda: the answer isn't what the API describes")
	}
	ch := v.Vehicle.Charging
	if ch == nil {
		var why []string
		for _, e := range v.Errors {
			why = append(why, fmt.Sprintf("%.60q", e.Type))
		}
		return Status{}, fmt.Errorf("skoda has no charging data for this car [%s]", strings.Join(why, ", "))
	}
	st := Status{SOC: percent(ch.Status.Battery.SOC), SOCAt: ch.CapturedAt}
	if t := percent(ch.Settings.Target); t != nil {
		st.MaxSOC = *t
	}
	st.KeyExpires, _ = time.Parse(time.RFC3339, res.Header.Get("X-API-Key-Expires-At"))
	return st, nil
}

func refusal(res *http.Response, body []byte) error {
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		var p struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(body, &p) == nil && strings.HasSuffix(p.Type, "/api-key-expired") {
			return ErrKeyExpired
		}
		return ErrKeyRefused
	case http.StatusTooManyRequests:
		s, err := strconv.ParseUint(res.Header.Get("Retry-After"), 10, 31)
		if err != nil {
			s = 0
		}
		return &RateError{RetryAfter: time.Duration(s) * time.Second}
	}
	return fmt.Errorf("skoda: HTTP %d", res.StatusCode)
}
