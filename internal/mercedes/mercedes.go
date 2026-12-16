// Package mercedes reads a Mercedes-Benz car's state (state of charge,
// electric range) from the same cloud API the Mercedes me app itself uses
// (the "BFF" endpoints behind the app). It is the unofficial route evcc and
// Home Assistant's mbapi2020 use: the user signs in once with the token
// helper the projects ship and pastes the resulting access and refresh
// tokens into the settings; the refresh token alone keeps the access token
// alive from here on. Nothing is written to the car; the package only reads.
//
// The region selects the backend the app talks to: EMEA (Europe) by default,
// APAC and NORAM share a second one.
package mercedes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Regions and their backend hosts, as the mobile app uses them. EMEA is the
// European default; APAC and NORAM both use the amap host.
const (
	RegionEMEA  = "EMEA"
	RegionAPAC  = "APAC"
	RegionNORAM = "NORAM"
)

// ValidRegion reports whether name is a supported region.
func ValidRegion(r string) bool {
	return r == RegionEMEA || r == RegionAPAC || r == RegionNORAM
}

const (
	idURL = "https://id.mercedes-benz.com"
	// App identity the servers expect. The version strings move with the app;
	// if the API starts rejecting them, the community projects update these.
	risApplicationVersion = "1.65.1 (3174)"
	risSdkVersion         = "4.4.2"
	risOsVersion          = "26.3"
	userAgent             = "MyCar/1.65.1 (com.daimler.ris.mercedesme.ece.ios; ios 26.3) Alamofire/5.4.0"
)

func hosts(region string) (bff, widget string) {
	switch region {
	case RegionAPAC, RegionNORAM:
		return "https://bff.amap-prod.mobilesdk.mercedes-benz.com",
			"https://widget.amap-prod.mobilesdk.mercedes-benz.com"
	default:
		return "https://bff.emea-prod.mobilesdk.mercedes-benz.com",
			"https://widget.emea-prod.mobilesdk.mercedes-benz.com"
	}
}

// ErrNotConfigured is returned when the client has no refresh token yet.
var ErrNotConfigured = errors.New("no Mercedes refresh token")

// Vehicle is one car of the account.
type Vehicle struct {
	VIN string
	Fin string
}

// Status is one car's read state.
type Status struct {
	SOC     float64   // state of charge, %
	SOCAt   time.Time // when the value changed in the car; zero when unknown
	RangeKm int       // electric range, 0 when unknown
	// MaxSOC is the charge limit set in the Mercedes app for the selected
	// charge program, %: the car stops charging there. 0 when unknown.
	MaxSOC float64
}

// maxSOC is the charge limit of the selected charge program, from the
// chargePrograms and selectedChargeProgram attributes. The entry is matched
// by its program, and failing that by position (mbapi2020 indexes the list
// with the selected program). 0 when the car reports neither.
func maxSOC(attrs map[string]attribute) float64 {
	cp, ok := attrs["chargePrograms"]
	if !ok || cp.status != 0 || len(cp.programs) == 0 {
		return 0
	}
	sel := int64(0)
	if s, ok := attrs["selectedChargeProgram"]; ok {
		if v, ok := s.number(); ok {
			sel = int64(v)
		}
	}
	pick := func(p chargeProgram) float64 {
		if p.maxSOC <= 0 || p.maxSOC > 100 {
			return 0
		}
		return float64(p.maxSOC)
	}
	for _, p := range cp.programs {
		if p.program == sel {
			return pick(p)
		}
	}
	if sel >= 0 && sel < int64(len(cp.programs)) {
		return pick(cp.programs[sel])
	}
	return 0
}

// ErrNoSOC is returned when the car reports its state of charge as not
// available (asleep, or a status other than valid): there is no value, which
// is not the same as an empty battery.
var ErrNoSOC = errors.New("the car reports no state of charge")

// ErrTokenRejected is the token endpoint refusing the refresh token: it was
// revoked or already used, and only signing in again helps.
var ErrTokenRejected = errors.New("the refresh token was rejected")

// rejected marks an error as ErrTokenRejected without changing its message.
type rejected struct{ error }

func (rejected) Is(target error) bool { return target == ErrTokenRejected }

// Client reads vehicle state for one account. Create it with New; the token
// pair is refreshed lazily and kept in memory. The zero URLs are the real
// endpoints; tests override them.
type Client struct {
	HTTP         *http.Client
	Region       string
	RefreshToken string

	// OnTokens, when set, is called after the token endpoint answered with
	// a new token pair (refresh is the possibly rotated refresh token), so
	// the caller can persist it: a rotated refresh token that only lives in
	// memory is lost at the next restart, and the old one no longer works.
	// It runs after the client's lock is released.
	OnTokens func(access, refresh string)

	mu    sync.Mutex
	token string    // current access token
	exp   time.Time // its expiry
	// session and device ids are stable per client, like one phone
	session string
	device  string
	tracker string

	id     string
	bff    string
	widget string
}

// New creates a client. refreshToken alone is enough: the first call mints
// an access token with it.
func New(region, refreshToken string) *Client {
	bff, widget := hosts(region)
	return &Client{
		HTTP:         &http.Client{Timeout: 30 * time.Second},
		Region:       region,
		RefreshToken: refreshToken,
		session:      uuid(),
		device:       uuid(),
		tracker:      uuid(),
		id:           idURL,
		bff:          bff,
		widget:       widget,
	}
}

// SetAccessToken seeds the access token the user pasted. It is only a
// starting point: when it is expired or wrong the refresh token mints a new
// one.
func (c *Client) SetAccessToken(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tok != "" {
		c.token = tok
		// No expiry was pasted, so treat it as nearly stale: one refresh and
		// then the minted token's own expiry.
		c.exp = time.Time{}
	}
}

// SetEndpoints points the client at other backends. Tests use it; production
// callers never need it.
func (c *Client) SetEndpoints(id, bff, widget string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != "" {
		c.id = id
	}
	if bff != "" {
		c.bff = bff
	}
	if widget != "" {
		c.widget = widget
	}
}

// SetFreshAccessToken seeds an access token that counts as valid for an
// hour, so tests can exercise the data endpoints without the token one.
func (c *Client) SetFreshAccessToken(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = tok
	c.exp = time.Now().Add(time.Hour)
}

// Vehicle is fetched from the account's vehicle list.
type vehiclesResponse struct {
	AssignedVehicles []apiVehicle `json:"AssignedVehicles"`
	Fleets           []struct {
		BookedVehicles []apiVehicle `json:"BookedVehicles"`
	} `json:"Fleets"`
}

type apiVehicle struct {
	Vin string `json:"Vin"`
	Fin string `json:"Fin"`
}

// Vehicles lists the account's cars.
func (c *Client) Vehicles(ctx context.Context) ([]Vehicle, error) {
	tok, err := c.access(ctx)
	if err != nil {
		return nil, err
	}
	var res vehiclesResponse
	if err := c.getJSON(ctx, tok, c.bff+"/v2/vehicles", &res); err != nil {
		return nil, err
	}
	var out []Vehicle
	add := func(v apiVehicle) {
		if v.Vin != "" || v.Fin != "" {
			out = append(out, Vehicle{VIN: v.Vin, Fin: v.Fin})
		}
	}
	for _, v := range res.AssignedVehicles {
		add(v)
	}
	for _, f := range res.Fleets {
		for _, v := range f.BookedVehicles {
			add(v)
		}
	}
	return out, nil
}

// Status reads one car's current state.
func (c *Client) Status(ctx context.Context, vin string) (Status, error) {
	tok, err := c.access(ctx)
	if err != nil {
		return Status{}, err
	}
	body, err := c.get(ctx, tok, c.widget+"/v1/vehicle/"+url.PathEscape(vin)+"/vehicleattributes")
	if err != nil {
		return Status{}, err
	}
	upd, err := decodeUpdate(body)
	if err != nil {
		return Status{}, fmt.Errorf("decoding %s state: %w", vin, err)
	}
	a, ok := upd.attrs["soc"]
	if !ok {
		return Status{}, fmt.Errorf("no state of charge in %s's state", vin)
	}
	soc, ok := a.number()
	if !ok || soc < 0 || soc > 100 {
		return Status{}, fmt.Errorf("%s: %w", vin, ErrNoSOC)
	}
	st := Status{SOC: soc, MaxSOC: maxSOC(upd.attrs)}
	// The attribute's own timestamp is when the car measured the value; the
	// update's emit time is only when the backend sent it.
	switch {
	case a.atMs > 0:
		st.SOCAt = time.UnixMilli(a.atMs)
	case upd.at > 0:
		st.SOCAt = time.UnixMilli(upd.at)
	}
	if r, ok := upd.attrs["rangeelectric"]; ok {
		if km, ok := r.number(); ok && km >= 0 {
			st.RangeKm = int(km)
		}
	}
	return st, nil
}

// getJSON issues a GET and decodes a JSON response.
func (c *Client) getJSON(ctx context.Context, token, uri string, v any) error {
	body, err := c.get(ctx, token, uri)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%s: %w", uri, err)
	}
	return nil
}

func (c *Client) get(ctx context.Context, token, uri string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}
	c.appHeaders(req, false)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("%s: HTTP %d: %s", uri, res.StatusCode, clip(body))
	}
	return body, nil
}

// appHeaders sets the headers the app's requests carry (RIS identity, locale
// and session ids). The token endpoint additionally wants Stage/X-Device-Id
// and a form content type.
func (c *Client) appHeaders(req *http.Request, authServer bool) {
	req.Header.Set("Ris-Os-Name", "ios")
	req.Header.Set("Ris-Os-Version", risOsVersion)
	req.Header.Set("Ris-Sdk-Version", risSdkVersion)
	req.Header.Set("Ris-Application-Version", risApplicationVersion)
	req.Header.Set("X-Applicationname", "mycar-store-ece")
	req.Header.Set("X-Locale", "en-GB")
	req.Header.Set("Accept-Language", "en-GB")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Sessionid", c.session)
	req.Header.Set("X-Trackingid", c.tracker)
	if authServer {
		req.Header.Set("Stage", "prod")
		req.Header.Set("X-Device-Id", c.device)
		req.Header.Set("X-Request-Id", uuid())
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
}

// access returns a valid access token, minting one with the refresh token
// when needed (or when the current one is close to its expiry). A minted
// pair is handed to OnTokens once the lock is released.
func (c *Client) access(ctx context.Context) (string, error) {
	c.mu.Lock()
	tok, minted, err := c.accessLocked(ctx)
	refresh, notify := c.RefreshToken, c.OnTokens
	c.mu.Unlock()
	if err == nil && minted && notify != nil {
		notify(tok, refresh)
	}
	return tok, err
}

func (c *Client) accessLocked(ctx context.Context) (token string, minted bool, err error) {
	if c.RefreshToken == "" {
		return "", false, ErrNotConfigured
	}
	if c.token != "" && time.Now().Add(30*time.Second).Before(c.exp) {
		return c.token, false, nil
	}
	if c.id == "" { // only in tests that never mock the token endpoint
		return "", false, ErrNotConfigured
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.RefreshToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.id+"/as/token.oauth2",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", false, err
	}
	c.appHeaders(req, true)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", false, err
	}
	if res.StatusCode >= 400 {
		err := fmt.Errorf("token refresh: HTTP %d: %s", res.StatusCode, clip(body))
		if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized {
			err = rejected{err}
		}
		return "", false, err
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", false, fmt.Errorf("token refresh: %w", err)
	}
	if tok.AccessToken == "" {
		return "", false, errors.New("token refresh: no access token in the response")
	}
	c.token = tok.AccessToken
	if tok.ExpiresIn > 0 {
		c.exp = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	} else {
		c.exp = time.Now().Add(time.Hour)
	}
	if tok.RefreshToken != "" {
		c.RefreshToken = tok.RefreshToken // the server may rotate it
	}
	return c.token, true, nil
}

// clip shortens an error body to one line.
func clip(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:199] + "…"
	}
	return s
}

// uuid is a random v4 id as the session/device/tracking headers want.
func uuid() string {
	var b [16]byte
	rand.Read(b[:]) // crypto/rand never fails on the platforms we build
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
