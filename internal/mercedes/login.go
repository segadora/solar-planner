// The Mercedes me app's own login flow, performed with the account's email
// and password. It is the same sequence the mbapi2020 project runs: an OAuth
// authorization request against the identity service (PKCE, the app's
// client id), the CIAM web login steps (username, password, prompts), and the
// code exchange at the end. It only signs in: prompts that ask the account
// holder to agree to something (new terms of use) stop the flow. The result is the access and refresh token pair
// the app then keeps alive itself — no external token helper needed.
//
// The flow deliberately impersonates the phone app's web login: the CIAM
// endpoints check the user agent and a device cookie, and the final redirect
// goes to the app's custom URL scheme (rismycar://) which this flow never
// follows — the authorization code is read from the redirect location.
package mercedes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

const (
	loginClientID    = "62778dc4-1de3-44f4-af95-115f06a3a008" // the Mercedes me iOS app's client id
	loginRedirect    = "rismycar://login-callback"
	loginScope       = "email profile ciam-uid phone openid offline_access"
	safariUA         = "Mozilla/5.0 (iPhone; CPU iPhone OS 15_8_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/15.6.6 Mobile/15E148 Safari/604.1"
	appUA            = "Mercedes-Benz/3044 CFNetwork/3860.400.22 Darwin/25.3.0"
	deviceCookie     = "CIAM.DEVICE"
	tooManyRedirects = 10
)

// ErrLegalTerms is returned when Mercedes wants the account holder to accept
// new terms first. The flow does not accept them on the user's behalf.
var ErrLegalTerms = errors.New("new terms of use are waiting: Mercedes asks you to accept them first; open the Mercedes me app (or id.mercedes-benz.com), accept them there and sign in again")

// A two-factor login does not stop the flow: the password step answers
// GOTO_LOGIN_OTP, Mercedes sends a code by email (the "TAN" mail), and the
// paused flow submits it to /ciam/auth/login/otp in the same session — the
// same step the app's web view performs. See Paused.

// Tokens is what a successful login yields. Refresh is the important one:
// the access token is re-minted with it whenever needed.
type Tokens struct {
	Access   string
	Refresh  string
	Expires  time.Time // the access token's expiry, zero when unknown
	Region   string
	DeviceID string // the CIAM device id the session ran under
}

type loginFlow struct {
	hc      *http.Client // follows redirects within the identity service
	noRedir *http.Client // does not follow: reads the redirect location
	base    string       // https://id.mercedes-benz.com
	device  string       // stable CIAM.DEVICE cookie
	session string
	// rid is the CIAM request id of this sign-in. The login page keeps one
	// for the whole session and sends it with the password, the passkey
	// prompt and the two-factor code: the code step only continues the
	// attempt whose rid passed the password step (a fresh one answers
	// GOTO_LOGIN_PASS, i.e. "start with the password").
	rid  string
	pkce codePair
}

// codePair is the PKCE proof pair: the verifier goes into the token exchange,
// the S256 challenge into the authorization request.
type codePair struct{ verifier, challenge string }

func newCodePair() (codePair, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return codePair{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	return codePair{verifier, base64.RawURLEncoding.EncodeToString(sum[:])}, nil
}

// Login signs in with the account's email and password and returns the token
// pair. When the account has two-factor login, the flow stops at the code
// step Mercedes puts after the password (it sends a code by email then):
// Login then returns a paused flow, no tokens and no error, and Finish
// completes it with that code. A nil paused means the tokens are complete.
// base overrides the identity service (tests); empty uses the real one.
// A cookie jar carries the device cookie through the flow's redirects.
func Login(ctx context.Context, region, email, password, base string) (Tokens, *Paused, error) {
	if email == "" || password == "" {
		return Tokens{}, nil, errors.New("email and password are both needed")
	}
	cp, err := newCodePair()
	if err != nil {
		return Tokens{}, nil, err
	}
	if base == "" {
		base = "https://id.mercedes-benz.com"
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return Tokens{}, nil, err
	}
	host, _ := url.Parse(base + "/")
	device, session := uuid(), uuid()
	jar.SetCookies(host, []*http.Cookie{{Name: deviceCookie, Value: device, Path: "/"}})
	hc := &http.Client{Timeout: 60 * time.Second, Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !strings.HasPrefix(req.URL.Scheme, "http") {
				// The login ends in the app's custom URL scheme; Go cannot
				// follow it anyway, and the code is read from the Location.
				return fmt.Errorf("stopped at %s", req.URL)
			}
			if len(via) >= tooManyRedirects {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}}
	noRedir := *hc
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f := &loginFlow{hc: hc, noRedir: &noRedir, base: base, device: device, session: session, rid: uuid(), pkce: cp}
	return f.run(ctx, region, email, password)
}

// run walks the flow: authorization request, CIAM login steps, resume, and
// the token exchange. A two-factor account pauses it at the code step.
func (f *loginFlow) run(ctx context.Context, region, email, password string) (Tokens, *Paused, error) {
	// 1. The authorization request: its redirects land on the login page,
	// whose URL carries the resume path the last step needs.
	resumePath, err := f.authorize(ctx)
	if err != nil {
		return Tokens{}, nil, err
	}
	// 2. The user agent hint the login page sends (best effort).
	f.sendUA(ctx)
	// 3. Username, then password: the password step answers with the
	// pre-login token (and any prompts to clear first). A two-factor
	// account answers GOTO_LOGIN_OTP instead: the flow pauses here, and
	// Paused.Finish submits the code Mercedes sent.
	token, paused, err := f.credentials(ctx, email, password)
	if err != nil {
		return Tokens{}, nil, err
	}
	if paused {
		return Tokens{}, &Paused{f: f, region: region, email: email, resume: resumePath}, nil
	}
	// 4. Resume the authorization with that token: the answer is a redirect
	// to the app's scheme with the authorization code.
	code, err := f.resume(ctx, resumePath, token)
	if err != nil {
		return Tokens{}, nil, err
	}
	// 5. Exchange the code for the token pair.
	tok, err := f.exchange(ctx, region, code)
	return tok, nil, err
}

// Paused is a sign-in waiting for the second-factor code of a two-factor
// login: the password step answered GOTO_LOGIN_OTP, which also sends a code
// by email. It keeps the live session (cookies, PKCE pair, resume path), so
// Finish has to run while that session is valid — a code entered much later
// starts a fresh sign-in instead.
type Paused struct {
	f      *loginFlow
	region string
	email  string
	resume string // the authorization's resume path from the first step
}

// ErrCodeRejected is a two-factor code Mercedes did not accept (mistyped,
// or an older mail's). The paused sign-in stays usable: enter the code again.
var ErrCodeRejected = errors.New("the code was not accepted; check it and enter it again, or use the newest mail's code")

// ErrSignInExpired is the code step sending the flow back to the password:
// the paused sign-in is over and has to start again.
var ErrSignInExpired = errors.New("the paused sign-in ended: Mercedes asks for the password again; sign in again with the email and password")

// Finish completes a paused sign-in with the code Mercedes sent. It submits
// the code in the paused session as the login page does (POST
// /ciam/auth/login/otp, the code in the password field, the session's rid),
// declines a passkey offer like the password step, then resumes the
// authorization and exchanges the code for the token pair exactly as a
// one-factor sign-in would. ErrCodeRejected leaves the pause usable for
// another try; other errors end it.
func (p *Paused) Finish(ctx context.Context, code string) (Tokens, error) {
	if code == "" {
		return Tokens{}, errors.New("the code Mercedes sent is needed to finish the sign-in")
	}
	body, err := p.f.post(ctx, "/ciam/auth/login/otp", fmt.Sprintf(
		`{"username":%q,"password":%q,"rememberMe":false,"rid":%q}`, p.email, code, p.f.rid))
	if err != nil {
		var he *httpError
		if errors.As(err, &he) && he.status >= 400 && he.status < 500 {
			return Tokens{}, fmt.Errorf("%w (%v)", ErrCodeRejected, err)
		}
		return Tokens{}, fmt.Errorf("code step: %w", err)
	}
	var pre struct {
		Result             string `json:"result"`
		Token              string `json:"token"`
		PasskeyDemoEnabled bool   `json:"passkeyDemoEnabled"`
	}
	if err := json.Unmarshal(body, &pre); err != nil {
		return Tokens{}, fmt.Errorf("code step: the answer was not JSON: %w", err)
	}
	if pre.PasskeyDemoEnabled {
		body, err = p.f.post(ctx, "/ciam/auth/disablePasskeyDemo", fmt.Sprintf(
			`{"username":%q,"password":%q,"rememberMe":false,"rid":%q,"disablePasskeyDemo":true}`,
			p.email, code, p.f.rid))
		if err != nil {
			return Tokens{}, fmt.Errorf("passkey prompt: %w", err)
		}
		if err := json.Unmarshal(body, &pre); err != nil {
			return Tokens{}, fmt.Errorf("passkey prompt: the answer was not JSON: %w", err)
		}
	}
	switch {
	case resumable(pre.Result) && pre.Token != "":
		authCode, err := p.f.resume(ctx, p.resume, pre.Token)
		if err != nil {
			return Tokens{}, err
		}
		return p.f.exchange(ctx, p.region, authCode)
	case pre.Result == "GOTO_LOGIN_OTP":
		return Tokens{}, ErrCodeRejected
	case pre.Result == "GOTO_LOGIN_PASS":
		return Tokens{}, ErrSignInExpired
	case pre.Result == "GOTO_LOGIN_LEGAL_TEXTS":
		return Tokens{}, ErrLegalTerms
	default:
		return Tokens{}, fmt.Errorf("unexpected code step result %q", pre.Result)
	}
}

// authorize starts the OAuth flow and returns the login page's resume path.
func (f *loginFlow) authorize(ctx context.Context) (string, error) {
	q := url.Values{
		"client_id":             {loginClientID},
		"code_challenge":        {f.pkce.challenge},
		"code_challenge_method": {"S256"},
		"redirect_uri":          {loginRedirect},
		"response_type":         {"code"},
		"scope":                 {loginScope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+"/as/authorization.oauth2?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	f.appHeaders(req)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	res, err := f.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("authorization request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode >= 400 {
		return "", fmt.Errorf("authorization request: HTTP %d", res.StatusCode)
	}
	u := res.Request.URL
	if u == nil {
		return "", errors.New("authorization request: no final URL")
	}
	resume := u.Query().Get("resume")
	if resume == "" {
		return "", errors.New("the login page did not offer a resume path (the login flow may have changed)")
	}
	return resume, nil
}

// sendUA posts the browser hint the login page sends; a failure here does
// not stop the flow (the app sends it best effort too).
func (f *loginFlow) sendUA(ctx context.Context) {
	body := `{"browserName":"Mobile Safari","browserVersion":"15.6.6","osName":"iOS"}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+"/ciam/auth/ua", strings.NewReader(body))
	if err != nil {
		return
	}
	f.safariHeaders(req, false)
	if res, err := f.hc.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
}

// credentials submits the username and password and declines the passkey
// setup offer on the way. New legal terms are not accepted here: they stop
// the flow with ErrLegalTerms, since agreeing to them is the account
// holder's decision. It returns the pre-login token the resume step needs;
// a two-factor account pauses the flow instead (paused true, no token).
func (f *loginFlow) credentials(ctx context.Context, email, password string) (token string, paused bool, err error) {
	if _, err := f.post(ctx, "/ciam/auth/login/user", fmt.Sprintf(`{"username":%q}`, email)); err != nil {
		return "", false, fmt.Errorf("username step: %w", err)
	}
	body, err := f.post(ctx, "/ciam/auth/login/pass", fmt.Sprintf(
		`{"username":%q,"password":%q,"rememberMe":false,"rid":%q}`, email, password, f.rid))
	if err != nil {
		return "", false, fmt.Errorf("password step: %w", err)
	}
	var pre struct {
		Result             string `json:"result"`
		Token              string `json:"token"`
		PasskeyDemoEnabled bool   `json:"passkeyDemoEnabled"`
	}
	if err := json.Unmarshal(body, &pre); err != nil {
		return "", false, fmt.Errorf("password step: the answer was not JSON: %w", err)
	}
	// The account was offered passkey setup: decline it and re-read.
	if pre.PasskeyDemoEnabled {
		body, err = f.post(ctx, "/ciam/auth/disablePasskeyDemo", fmt.Sprintf(
			`{"username":%q,"password":%q,"rememberMe":false,"rid":%q,"disablePasskeyDemo":true}`,
			email, password, f.rid))
		if err != nil {
			return "", false, fmt.Errorf("passkey prompt: %w", err)
		}
		if err := json.Unmarshal(body, &pre); err != nil {
			return "", false, fmt.Errorf("passkey prompt: the answer was not JSON: %w", err)
		}
	}
	switch {
	case resumable(pre.Result) && pre.Token != "":
		return pre.Token, false, nil
	case pre.Result == "GOTO_LOGIN_OTP":
		return "", true, nil
	case pre.Result == "GOTO_LOGIN_LEGAL_TEXTS":
		return "", false, ErrLegalTerms
	case pre.Token == "":
		return "", false, fmt.Errorf("the login did not produce a token (result %q)", pre.Result)
	default:
		return "", false, fmt.Errorf("unexpected login result %q", pre.Result)
	}
}

// resume posts the pre-login token and reads the authorization code from the
// redirect to the app's URL scheme.
func (f *loginFlow) resume(ctx context.Context, resumePath, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+resumePath,
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return "", err
	}
	f.safariHeaders(req, true)
	// The login page resumes with a plain form post. Without the form
	// content type the identity service does not read the token and starts
	// the login over: a redirect back to its login page with a new resume.
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	res, err := f.noRedir.Do(req)
	if err != nil {
		return "", fmt.Errorf("authorization resume: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode < 300 || res.StatusCode > 399 {
		return "", fmt.Errorf("authorization resume: HTTP %d", res.StatusCode)
	}
	loc := res.Header.Get("Location")
	if !strings.HasPrefix(loc, "rismycar://") {
		if u, err := url.Parse(loc); err == nil && strings.HasPrefix(u.Path, "/ciam/auth/login") {
			// The identity service did not take the token and started the
			// login over (the URL carries a fresh resume and encrypted
			// request info, both useless to show).
			return "", errors.New("authorization resume: Mercedes started the login over instead of finishing it; sign in again")
		}
		return "", fmt.Errorf("authorization resume: unexpected redirect %q", loc)
	}
	u, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("authorization resume: %w", err)
	}
	code := u.Query().Get("code")
	if code == "" {
		return "", errors.New("authorization resume: no code in the redirect")
	}
	return code, nil
}

// exchange trades the authorization code for the token pair.
func (f *loginFlow) exchange(ctx context.Context, region, code string) (Tokens, error) {
	form := url.Values{
		"client_id":     {loginClientID},
		"code":          {code},
		"code_verifier": {f.pkce.verifier},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {loginRedirect},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+"/as/token.oauth2",
		strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	f.appHeaders(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Stage", "prod")
	req.Header.Set("X-Device-Id", f.device)
	req.Header.Set("X-Request-Id", uuid())
	res, err := f.noRedir.Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("token exchange: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Tokens{}, err
	}
	if res.StatusCode >= 400 {
		return Tokens{}, fmt.Errorf("token exchange: HTTP %d: %s", res.StatusCode, strings.Join(strings.Fields(string(body)), " "))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return Tokens{}, errors.New("token exchange: no access token in the response")
	}
	out := Tokens{
		Access: tok.AccessToken, Refresh: tok.RefreshToken, Region: region, DeviceID: f.device,
	}
	if tok.ExpiresIn > 0 {
		out.Expires = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	if out.Refresh == "" {
		return Tokens{}, errors.New("token exchange: no refresh token in the response (the offline_access scope was not granted)")
	}
	return out, nil
}

// appHeaders sends the identity headers of one logged-in app session.
func (f *loginFlow) appHeaders(req *http.Request) {
	req.Header.Set("Ris-Os-Name", "ios")
	req.Header.Set("Ris-Os-Version", "26.3")
	req.Header.Set("Ris-Sdk-Version", "4.4.2")
	req.Header.Set("X-Locale", "en-GB")
	req.Header.Set("X-Trackingid", uuid())
	req.Header.Set("X-Sessionid", f.session)
	req.Header.Set("User-Agent", appUA)
	req.Header.Set("Accept-Language", "en-GB")
}

// safariHeaders sends the login web page's browser headers: the CIAM steps
// are a web flow inside the app's web view.
func (f *loginFlow) safariHeaders(req *http.Request, referer bool) {
	req.Header.Set("User-Agent", safariUA)
	req.Header.Set("Origin", f.base)
	if referer {
		req.Header.Set("Referer", f.base+"/ciam/auth/login")
	}
	req.Header.Set("Accept-Language", "de-DE,de;q=0.9")
}

// post sends a JSON body and returns the response body.
func (f *loginFlow) post(ctx context.Context, path, body string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	f.safariHeaders(req, true)
	req.Header.Set("Content-Type", "application/json")
	res, err := f.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, &httpError{status: res.StatusCode, body: strings.Join(strings.Fields(string(b)), " ")}
	}
	return b, nil
}

// resumable reports whether a CIAM step's result means "resume the
// authorization with the returned token". The login page knows exactly one
// such result, RESUME2OIDCP (it then posts the token to the resume path);
// RESUME2OIDC is accepted as well in case an older variant answers it.
func resumable(result string) bool {
	return result == "RESUME2OIDCP" || result == "RESUME2OIDC"
}

// httpError is an identity-service step that answered an HTTP error.
type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }
