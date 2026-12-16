package mercedes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// loginServer is a fake identity service: the whole CIAM flow in one
// handler, with the prompts and outcomes the test controls.
type loginServer struct {
	mu        sync.Mutex
	passkey   bool   // the password step offers passkey setup
	legal     bool   // the password step demands legal consent
	otp       bool   // the account has two-factor login
	acceptOTP string // the code the code step accepts
	gotOTP    string // the code the flow submitted last
	passRid   string // the rid the password step was sent with
	creds     string // the pre-login token the password step yields
	code      string // the authorization code the resume redirect carries
	noRefresh bool   // the token exchange omits the refresh token
	saw       []string
}

func (s *loginServer) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.saw = append(s.saw, r.URL.Path)
		switch r.URL.Path {
		case "/as/authorization.oauth2":
			// The real flow redirects to the login page whose URL carries
			// the resume path; the client must follow it.
			http.Redirect(w, r, "/ciam/auth/login?resume=/ciam/auth/resume/xyz", http.StatusFound)
		case "/ciam/auth/login":
			// The login page the authorization request lands on; its URL
			// carries the resume path.
			_, _ = w.Write([]byte(`<html><body>login</body></html>`))
		case "/ciam/auth/ua":
			_, _ = w.Write([]byte(`{}`))
		case "/ciam/auth/login/user":
			_, _ = w.Write([]byte(`{}`))
		case "/ciam/auth/login/pass":
			var pass struct {
				Rid string `json:"rid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&pass); err != nil {
				t.Errorf("password step body: %v", err)
			}
			s.passRid = pass.Rid
			switch {
			case s.otp:
				_, _ = w.Write([]byte(`{"result":"GOTO_LOGIN_OTP"}`))
			case s.passkey:
				s.passkey = false
				_, _ = w.Write([]byte(`{"result":"RESUME2OIDCP","token":"pre1","passkeyDemoEnabled":true}`))
			case s.legal:
				s.legal = false
				_, _ = w.Write([]byte(`{"result":"GOTO_LOGIN_LEGAL_TEXTS","homeCountry":"DK","consentCountry":"DK"}`))
			default:
				_, _ = w.Write([]byte(`{"result":"RESUME2OIDCP","token":"` + s.creds + `"}`))
			}
		case "/ciam/auth/login/otp":
			// The two-factor code step: the code arrives in the password
			// field, and a wrong one answers GOTO_LOGIN_OTP again. Like the
			// real service, it only continues the attempt whose rid passed
			// the password step; another rid is sent back to the password.
			var otp struct {
				Username string `json:"username"`
				Password string `json:"password"`
				Rid      string `json:"rid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&otp); err != nil {
				t.Errorf("code step body: %v", err)
			}
			s.gotOTP = otp.Password
			if otp.Rid == "" || otp.Rid != s.passRid {
				_, _ = w.Write([]byte(`{"result":"GOTO_LOGIN_PASS"}`))
			} else if s.acceptOTP == "" || otp.Password != s.acceptOTP {
				_, _ = w.Write([]byte(`{"result":"GOTO_LOGIN_OTP"}`))
			} else {
				_, _ = w.Write([]byte(`{"result":"RESUME2OIDCP","token":"pre2"}`))
			}
		case "/ciam/auth/disablePasskeyDemo":
			if s.legal {
				s.legal = false
				_, _ = w.Write([]byte(`{"result":"GOTO_LOGIN_LEGAL_TEXTS","homeCountry":"DK","consentCountry":"DK"}`))
			} else {
				_, _ = w.Write([]byte(`{"result":"RESUME2OIDCP","token":"pre1"}`))
			}
		case "/ciam/auth/toas/saveLoginConsent":
			_, _ = w.Write([]byte(`{"result":"RESUME2OIDCP","token":"pre2"}`))
		case "/ciam/auth/resume/xyz":
			// The resume answers with the redirect to the app's scheme. The
			// client must read the code from the location, not follow it.
			// Like the real service, a post it cannot read as a form with a
			// token starts the login over.
			if r.ParseForm() != nil || r.PostForm.Get("token") == "" {
				http.Redirect(w, r, "/ciam/auth/login?resume=/ciam/auth/resume/new", http.StatusFound)
				return
			}
			http.Redirect(w, r, "rismycar://login-callback?code="+s.code, http.StatusFound)
		case "/as/token.oauth2":
			if err := r.ParseForm(); err != nil {
				t.Errorf("token exchange form: %v", err)
			}
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != s.code ||
				r.Form.Get("code_verifier") == "" {
				t.Errorf("token exchange form = %v", r.Form)
			}
			body := `{"access_token":"at","expires_in":3600`
			if !s.noRefresh {
				body += `,"refresh_token":"rt"`
			}
			body += `}`
			_, _ = w.Write([]byte(body))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(404)
		}
	}
}

func TestLoginHappyPath(t *testing.T) {
	s := &loginServer{creds: "pre1", code: "authcode"}
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()

	tok, paused, err := Login(context.Background(), "EMEA", "me@example.com", "pw", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if paused != nil {
		t.Fatal("unexpected pause on the happy path")
	}
	if tok.Access != "at" || tok.Refresh != "rt" || tok.Region != "EMEA" {
		t.Fatalf("tokens = %+v", tok)
	}
	if tok.Expires.IsZero() {
		t.Error("no expiry")
	}
	joined := strings.Join(s.saw, " ")
	for _, want := range []string{"/as/authorization.oauth2", "/ciam/auth/login/user", "/ciam/auth/login/pass", "/ciam/auth/resume/xyz", "/as/token.oauth2"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the flow skipped %s (steps: %s)", want, joined)
		}
	}
}

func TestLoginDeclinesThePasskeyPrompt(t *testing.T) {
	s := &loginServer{creds: "pre1", code: "c2", passkey: true}
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	tok, paused, err := Login(context.Background(), "EMEA", "me@example.com", "pw", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if paused != nil {
		t.Fatal("unexpected pause when the passkey prompt was declined")
	}
	if tok.Refresh != "rt" {
		t.Fatalf("tokens = %+v", tok)
	}
	if !strings.Contains(strings.Join(s.saw, " "), "/ciam/auth/disablePasskeyDemo") {
		t.Error("the passkey prompt was not declined")
	}
}

// New terms of use are the account holder's to accept: the flow stops with
// ErrLegalTerms and never posts a consent, on its own or after the passkey
// prompt.
func TestLoginDoesNotAcceptLegalTerms(t *testing.T) {
	for _, passkey := range []bool{false, true} {
		s := &loginServer{creds: "pre1", code: "c2", passkey: passkey, legal: true}
		srv := httptest.NewServer(s.handler(t))
		_, _, err := Login(context.Background(), "EMEA", "me@example.com", "pw", srv.URL)
		srv.Close()
		if !errors.Is(err, ErrLegalTerms) {
			t.Fatalf("passkey=%v: err = %v, want ErrLegalTerms", passkey, err)
		}
		if strings.Contains(strings.Join(s.saw, " "), "saveLoginConsent") {
			t.Fatalf("passkey=%v: the legal consent was submitted", passkey)
		}
	}
}

// A two-factor account pauses the login at the code step: no tokens yet, no
// error, and Finish trades the code Mercedes sent for the pair — a wrong
// code stays paused, the right one resumes and exchanges in the same session.
func TestLoginTwoFactorPausesForTheCode(t *testing.T) {
	s := &loginServer{otp: true, acceptOTP: "123456", creds: "pre1", code: "c2"}
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()

	_, paused, err := Login(context.Background(), "EMEA", "me@example.com", "pw", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if paused == nil {
		t.Fatal("the two-factor login did not pause")
	}

	if _, err := paused.Finish(context.Background(), ""); err == nil {
		t.Fatal("an empty code was accepted")
	}
	if _, err := paused.Finish(context.Background(), "000000"); !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("wrong code: err = %v, want ErrCodeRejected", err)
	}
	tok, err := paused.Finish(context.Background(), "123456")
	if err != nil {
		t.Fatal(err)
	}
	if tok.Access != "at" || tok.Refresh != "rt" || tok.Region != "EMEA" {
		t.Fatalf("tokens = %+v", tok)
	}
	if s.gotOTP != "123456" {
		t.Errorf("the submitted code = %q, want 123456", s.gotOTP)
	}
	joined := strings.Join(s.saw, " ")
	for _, want := range []string{"/ciam/auth/login/otp", "/ciam/auth/resume/xyz", "/as/token.oauth2"} {
		if !strings.Contains(joined, want) {
			t.Errorf("Finish skipped %s (steps: %s)", want, joined)
		}
	}
}

func TestLoginMissingRefreshToken(t *testing.T) {
	s := &loginServer{creds: "pre1", code: "c", noRefresh: true}
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	tok, paused, err := Login(context.Background(), "EMEA", "me@example.com", "pw", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "refresh token") {
		t.Fatalf("err = %v, want a missing refresh token error", err)
	}
	if paused != nil || tok.Access != "" {
		t.Fatalf("a failed login must not pause or yield tokens (paused=%v, tokens=%+v)", paused, tok)
	}
}

func TestLoginRequiresCredentials(t *testing.T) {
	if _, _, err := Login(context.Background(), "EMEA", "", "pw", ""); err == nil {
		t.Fatal("empty email accepted")
	}
	if _, _, err := Login(context.Background(), "EMEA", "me@example.com", "", ""); err == nil {
		t.Fatal("empty password accepted")
	}
}
