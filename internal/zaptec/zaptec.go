// Package zaptec reads charger state from the Zaptec cloud API
// (https://api.zaptec.com) and starts/stops charging with its commands. It
// never changes the charger's settings; the only writes are the pause and
// resume commands the API defines for charging sessions.
package zaptec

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
	"sync"
	"time"
)

const DefaultBaseURL = "https://api.zaptec.com"

// Operating modes (ChargerOperatingMode).
const (
	ModeUnknown      = 0
	ModeDisconnected = 1
	ModeRequesting   = 2
	ModeCharging     = 3
	ModeFinished     = 5
)

// ModeName is a short English name for an operating mode.
func ModeName(m int) string {
	switch m {
	case ModeDisconnected:
		return "disconnected"
	case ModeRequesting:
		return "connected, waiting"
	case ModeCharging:
		return "charging"
	case ModeFinished:
		return "connected, finished"
	}
	return "unknown"
}

// Charger is one charger from the charger list.
type Charger struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	DeviceID      string `json:"deviceId"`
	OperatingMode int    `json:"operatingMode"`
	IsOnline      bool   `json:"isOnline"`
	// PowerW is the live charging power in watts, read from the charger's
	// state observations; 0 (omitted in JSON) when unknown.
	PowerW float64 `json:"powerW,omitempty"`
	// Paused is the charger's FinalStopActive observation: true when a pause
	// is in effect (charging can be resumed), false when it is not, nil when
	// the observation is missing (older firmware).
	Paused *bool `json:"paused,omitempty"`
}

// ChargePause and ChargeResume are the sendCommand ids for stopping and
// starting a charging session. ChargeAuthorize is not a sendCommand id:
// approving a charge request (a car plugged in and waiting for
// authorization) is its own, undocumented endpoint — the same one the
// Zaptec app calls.
const (
	ChargePause     = 506
	ChargeResume    = 507
	ChargeAuthorize = -1
)

func (c Charger) Charging() bool { return c.OperatingMode == ModeCharging }

// Connected reports whether a car is plugged in: waiting to charge,
// charging or finished charging but still connected.
func (c Charger) Connected() bool {
	switch c.OperatingMode {
	case ModeRequesting, ModeCharging, ModeFinished:
		return true
	}
	return false
}

// Client is safe for concurrent use. The access token is cached until
// shortly before it expires.
type Client struct {
	BaseURL  string
	Username string
	Password string
	HTTP     *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	backoff time.Time // after HTTP 429, no requests before this
	now     func() time.Time
	obsIds  map[string]string // state id → observation name, from /api/constants
}

func New(username, password string) *Client {
	return &Client{BaseURL: DefaultBaseURL, Username: username, Password: password,
		HTTP: &http.Client{Timeout: 20 * time.Second}}
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// ErrRateLimited is returned while backing off after HTTP 429.
var ErrRateLimited = errors.New("zaptec: rate limited, backing off")

func (c *Client) getToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.clock().Before(c.expires) {
		return c.token, nil
	}
	if c.Username == "" || c.Password == "" {
		return "", errors.New("zaptec: username and password are required")
	}
	form := url.Values{"grant_type": {"password"}, "username": {c.Username}, "password": {c.Password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/oauth/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("zaptec login: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized {
		return "", errors.New("zaptec login failed: wrong username or password")
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("zaptec login: HTTP %d", res.StatusCode)
	}
	var t struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &t); err != nil || t.AccessToken == "" {
		return "", errors.New("zaptec login: no access token in the response")
	}
	if t.ExpiresIn <= 0 {
		t.ExpiresIn = 3600
	}
	// Renew a minute early (or halfway for very short tokens).
	margin := time.Minute
	if d := time.Duration(t.ExpiresIn * float64(time.Second)); d < 2*margin {
		margin = d / 2
	}
	c.token = t.AccessToken
	c.expires = c.clock().Add(time.Duration(t.ExpiresIn*float64(time.Second)) - margin)
	return c.token, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	c.mu.Lock()
	wait := c.backoff
	c.mu.Unlock()
	if c.clock().Before(wait) {
		return ErrRateLimited
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx)
		if err != nil {
			return err
		}
		u := strings.TrimRight(c.BaseURL, "/") + path
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		res, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("zaptec: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		_ = res.Body.Close()
		switch {
		case res.StatusCode == http.StatusUnauthorized && attempt == 0:
			// Token revoked or expired early: log in again once.
			c.mu.Lock()
			c.token = ""
			c.mu.Unlock()
			continue
		case res.StatusCode == http.StatusTooManyRequests:
			d := time.Minute
			if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
				d = time.Duration(s) * time.Second
			}
			c.mu.Lock()
			c.backoff = c.clock().Add(d)
			c.mu.Unlock()
			return ErrRateLimited
		case res.StatusCode == http.StatusForbidden:
			return errors.New("zaptec: access denied (the account needs owner or service access to the installation)")
		case res.StatusCode != http.StatusOK:
			return fmt.Errorf("zaptec %s: HTTP %d", path, res.StatusCode)
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("zaptec %s: %w", path, err)
		}
		return nil
	}
	return errors.New("zaptec: unauthorized")
}

// Chargers lists the chargers in an installation (all accessible chargers
// when installationID is empty).
func (c *Client) Chargers(ctx context.Context, installationID string) ([]Charger, error) {
	var all []Charger
	for page := 0; page < 10; page++ {
		q := url.Values{"PageSize": {"100"}, "PageIndex": {strconv.Itoa(page)}}
		if installationID != "" {
			q.Set("InstallationId", installationID)
		}
		var res struct {
			Pages int       `json:"pages"`
			Data  []Charger `json:"data"`
		}
		if err := c.get(ctx, "/api/chargers", q, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Data...)
		if page+1 >= res.Pages {
			break
		}
	}
	return all, nil
}

// observationIDs returns the state id → observation name table
// ("TotalChargePower" …), fetched from the API's constants and cached. A
// failed fetch is not remembered: the next call retries.
func (c *Client) observationIDs(ctx context.Context) (map[string]string, error) {
	c.mu.Lock()
	ids, ok := c.obsIds, c.obsIds != nil
	c.mu.Unlock()
	if ok {
		return ids, nil
	}
	var res map[string]any
	if err := c.get(ctx, "/api/constants", nil, &res); err != nil {
		return nil, err
	}
	ids = map[string]string{}
	collectObservationIDs(res, ids)
	if len(ids) == 0 {
		return nil, errors.New("zaptec: no observation ids in the constants")
	}
	c.mu.Lock()
	c.obsIds = ids
	c.mu.Unlock()
	return ids, nil
}

// collectObservationIDs walks the constants JSON and gathers every
// "Observations"/"ObservationIds" table — the top-level one and the copies
// nested per device type — as id → name.
func collectObservationIDs(v any, ids map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, sub := range t {
			if k == "Observations" || k == "ObservationIds" {
				if m, ok := sub.(map[string]any); ok {
					for name, id := range m {
						ids[fmt.Sprint(id)] = name
					}
				}
			}
			collectObservationIDs(sub, ids)
		}
	case []any:
		for _, sub := range t {
			collectObservationIDs(sub, ids)
		}
	}
}

// State is one charger's interesting observations from its state endpoint.
type State struct {
	// PowerW is the live charging power; PowerOK is false when the charger
	// reports none (offline or idle).
	PowerW  float64
	PowerOK bool
	// Paused is FinalStopActive: a pause (or scheduled stop) is in effect.
	// PausedOK is false when the observation is missing.
	Paused   bool
	PausedOK bool
	// SessionKWh is the energy delivered in the current session
	// ("TotalChargePowerSession"); SessionOK is false when not reported.
	SessionKWh float64
	SessionOK  bool
}

// State reads the charger's state observations: the live power
// ("TotalChargePower"), the pause flag ("FinalStopActive") and the current
// session's energy ("TotalChargePowerSession").
func (c *Client) State(ctx context.Context, chargerID string) (State, error) {
	ids, err := c.observationIDs(ctx)
	if err != nil {
		return State{}, err
	}
	powerID, pausedID, sessionID := "", "", ""
	for id, name := range ids {
		n := strings.ReplaceAll(name, "_", "")
		if strings.EqualFold(n, "totalchargepower") {
			powerID = id
		}
		if strings.EqualFold(n, "finalstopactive") {
			pausedID = id
		}
		if strings.EqualFold(n, "totalchargepowersession") {
			sessionID = id
		}
	}
	var st []struct {
		StateId       any `json:"StateId"`
		Value         any `json:"Value"`
		ValueAsString any `json:"ValueAsString"`
	}
	if err := c.get(ctx, "/api/chargers/"+chargerID+"/state", nil, &st); err != nil {
		return State{}, err
	}
	var out State
	for _, e := range st {
		id := fmt.Sprint(e.StateId)
		var raw any
		switch {
		case e.Value != nil:
			raw = e.Value
		case e.ValueAsString != nil:
			raw = e.ValueAsString
		default:
			continue
		}
		var s string
		switch n := raw.(type) {
		case float64:
			s = fmt.Sprint(n)
		case string:
			s = n
		default:
			continue
		}
		switch id {
		case powerID:
			if w, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && w >= 0 && w <= 1e6 {
				out.PowerW, out.PowerOK = w, true
			}
		case sessionID:
			if k, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && k >= 0 && k <= 1e5 {
				out.SessionKWh, out.SessionOK = k, true
			}
		case pausedID:
			if b, err := strconv.ParseBool(strings.TrimSpace(s)); err == nil {
				out.Paused, out.PausedOK = b, true
			}
		}
	}
	return out, nil
}

// Power reads the charger's live charging power in watts. ok is false when
// the observation is absent — an offline or idle charger may not report it.
func (c *Client) Power(ctx context.Context, chargerID string) (float64, bool, error) {
	st, err := c.State(ctx, chargerID)
	return st.PowerW, st.PowerOK, err
}

// ErrNoOp marks a sendCommand the server rejected because the charger is not
// in the state the command needs (HTTP 528): pausing a charger that isn't
// charging, or resuming one that isn't paused. It is not an error the caller
// must retry — the charger's state changed underneath the decision.
var ErrNoOp = errors.New("zaptec: command rejected, the charger is not in the state it needs")

// Command sends a charging command (ChargePause, ChargeResume or
// ChargeAuthorize) to one charger. The endpoint answers 200 with a small
// status JSON (authorize: an empty body).
func (c *Client) Command(ctx context.Context, chargerID string, command int) error {
	if command == ChargeAuthorize {
		return c.post(ctx, chargerID, "/authorizecharge", "authorizecharge")
	}
	return c.post(ctx, chargerID, "/sendCommand/"+strconv.Itoa(command), "sendCommand "+strconv.Itoa(command))
}

// post runs the retry and backoff logic every command shares: a login on a
// stale token, the 429 backoff and the typed access-denied error.
func (c *Client) post(ctx context.Context, chargerID, suffix, what string) error {
	c.mu.Lock()
	wait := c.backoff
	c.mu.Unlock()
	if c.clock().Before(wait) {
		return ErrRateLimited
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimRight(c.BaseURL, "/")+"/api/chargers/"+chargerID+suffix,
			nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		res, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("zaptec: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
		_ = res.Body.Close()
		switch {
		case res.StatusCode == http.StatusUnauthorized && attempt == 0:
			c.mu.Lock()
			c.token = ""
			c.mu.Unlock()
			continue
		case res.StatusCode == http.StatusTooManyRequests:
			d := time.Minute
			if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
				d = time.Duration(s) * time.Second
			}
			c.mu.Lock()
			c.backoff = c.clock().Add(d)
			c.mu.Unlock()
			return ErrRateLimited
		case res.StatusCode == http.StatusForbidden:
			return errors.New("zaptec: access denied (control needs owner or service access to the charger)")
		case res.StatusCode == 528:
			return fmt.Errorf("%w (HTTP 528)", ErrNoOp)
		case res.StatusCode >= 400:
			return fmt.Errorf("zaptec %s: HTTP %d: %s", what, res.StatusCode, clipBody(body))
		}
		return nil
	}
	return errors.New("zaptec: unauthorized")
}

// clipBody shortens an error body to one line.
func clipBody(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:199] + "…"
	}
	return s
}
