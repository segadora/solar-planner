// Package integrations tracks whether each outside service may be called on
// a schedule. A user can switch an integration off, and one that fails
// Threshold attempts in a row is switched off automatically; in between,
// failures back off exponentially. The state lives in the shared database because the web
// server and the short-lived cron commands must agree on it.
package integrations

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The covered integrations. The inverter connection is deliberately not one
// of them: it carries the inverter writes and the guard, and switching it off after a
// network blip would silently stop all control.
const (
	EnergiDataService = "energidataservice"
	Carnot            = "carnot"
	Solcast           = "solcast"
	AI                = "ai"
)

// Names lists the covered integrations in display order.
var Names = []string{EnergiDataService, Carnot, Solcast, AI}

var titles = map[string]string{
	EnergiDataService: "Energi Data Service",
	Carnot:            "Carnot",
	Solcast:           "Solcast",
	AI:                "AI review",
}

// Title is the human name of an integration ("" if unknown).
func Title(name string) string { return titles[name] }

// Known reports whether name is a covered integration.
func Known(name string) bool { _, ok := titles[name]; return ok }

// Threshold is the number of failed attempts in a row that disables an
// integration automatically.
const Threshold = 10

const (
	baseBackoff = time.Minute
	maxBackoff  = 2 * time.Hour
)

// Backoff is the wait after the n-th failure in a row: 1 min doubling up to 2 h.
func Backoff(n int) time.Duration {
	if n < 1 {
		return 0
	}
	d := baseBackoff
	for i := 1; i < n; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return d
}

var (
	// ErrDisabled is returned by Allow for a disabled integration.
	ErrDisabled = errors.New("integration disabled")
	// ErrBackoff is returned by Allow inside the backoff window.
	ErrBackoff = errors.New("integration backing off")
)

// State is one integration's state. A missing row is enabled, no failures.
type State struct {
	Name        string
	Title       string
	Disabled    bool
	Auto        bool // disabled by the failure threshold, not by the user
	Failures    int
	NextAttempt *time.Time // nil when not backing off
	LastError   string
	LastFailure int64 // unix seconds, 0 = never
	DisabledAt  int64 // unix seconds, 0 = not disabled
}

type Store struct{ db *sql.DB }

// NewStore wraps db; the table comes from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

type row struct {
	disabled, auto               bool
	failures                     int
	next, lastFailure, disabledA int64
	lastError                    string
}

func (s *Store) get(name string) (row, error) {
	var r row
	err := s.db.QueryRow(`SELECT disabled, auto, failures, next_attempt, last_error, last_failure, disabled_at
		FROM integration_state WHERE name = $1`, name).
		Scan(&r.disabled, &r.auto, &r.failures, &r.next, &r.lastError, &r.lastFailure, &r.disabledA)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, nil
	}
	return r, err
}

// Allow reports whether name may be called now. A disabled integration is
// refused with ErrDisabled, also when force is set; inside the backoff window
// it is refused with ErrBackoff unless force is set (the cmd/* -force flag, or
// a call the user started themselves).
func (s *Store) Allow(name string, now time.Time, force bool) error {
	r, err := s.get(name)
	if err != nil {
		return err
	}
	if r.disabled {
		if r.auto {
			return fmt.Errorf("%w automatically after %d failed attempts in a row: %s", ErrDisabled, r.failures, r.lastError)
		}
		return fmt.Errorf("%w by the user", ErrDisabled)
	}
	if !force && now.Unix() < r.next {
		at := time.Unix(r.next, 0).In(now.Location()).Format("15:04")
		if r.failures == 1 {
			return fmt.Errorf("%w after 1 failed attempt, next attempt at %s", ErrBackoff, at)
		}
		return fmt.Errorf("%w after %d failed attempts, next attempt at %s", ErrBackoff, r.failures, at)
	}
	return nil
}

// Success resets the failure streak. It only writes when there is something to
// reset.
func (s *Store) Success(name string) error {
	_, err := s.db.Exec(`UPDATE integration_state SET failures = 0, next_attempt = 0, last_error = '', last_failure = 0
		WHERE name = $1 AND disabled = 0 AND (failures != 0 OR next_attempt != 0 OR last_error != '' OR last_failure != 0)`, name)
	return err
}

// Failure records a failed attempt and schedules the next one. It reports true
// exactly when this call disabled the integration, so with several processes
// (web server, cron commands) exactly one of them logs the disable.
//
// The increment is a single UPDATE ... RETURNING, so concurrent failures from
// different processes cannot overwrite each other's count; there is no
// read-then-write. A disabled integration is left alone (the guard
// "disabled = 0" is on every write).
func (s *Store) Failure(name string, err error, now time.Time) (autoDisabled bool, retErr error) {
	msg := ""
	if err != nil {
		msg = Compact(err.Error())
	}
	if _, e := s.db.Exec(`INSERT INTO integration_state (name) VALUES ($1) ON CONFLICT DO NOTHING`, name); e != nil {
		return false, e
	}
	var failures int
	e := s.db.QueryRow(`UPDATE integration_state SET failures = failures + 1, last_error = $1, last_failure = $2
		WHERE name = $3 AND disabled = 0 RETURNING failures`, msg, now.Unix(), name).Scan(&failures)
	if errors.Is(e, sql.ErrNoRows) { // disabled meanwhile, by the user or another process
		return false, nil
	}
	if e != nil {
		return false, e
	}
	next := now.Add(Backoff(failures)).Unix()
	if failures >= Threshold {
		// Only the process whose UPDATE flips disabled 0 -> 1 reports it.
		res, e := s.db.Exec(`UPDATE integration_state SET disabled = 1, auto = 1, disabled_at = $1, next_attempt = $2,
			failures = LEAST(failures, $3) WHERE name = $4 AND disabled = 0`, now.Unix(), next, Threshold, name)
		if e != nil {
			return false, e
		}
		n, e := res.RowsAffected()
		return n == 1, e
	}
	// The failures check keeps a slower writer from overwriting a later failure's schedule.
	_, e = s.db.Exec(`UPDATE integration_state SET next_attempt = $1 WHERE name = $2 AND disabled = 0 AND failures = $3`,
		next, name, failures)
	return false, e
}

// SetEnabled switches an integration on or off by hand and reports whether
// that changed anything (false for enabling an enabled integration or
// disabling one the user already disabled). Enabling a disabled integration
// clears the whole state (failures, backoff, automatic disable, error).
func (s *Store) SetEnabled(name string, enabled bool, now time.Time) (changed bool, err error) {
	const clear = `disabled = 0, auto = 0, failures = 0, next_attempt = 0, last_error = '', last_failure = 0, disabled_at = 0`
	if enabled {
		res, err := s.db.Exec(`UPDATE integration_state SET `+clear+` WHERE name = $1 AND disabled = 1`, name)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		// Enabling an enabled integration changes nothing: a running backoff
		// streak is kept.
		return n > 0, nil
	}
	if _, err := s.db.Exec(`INSERT INTO integration_state (name) VALUES ($1) ON CONFLICT DO NOTHING`, name); err != nil {
		return false, err
	}
	// Also turns an automatic disable into a manual one.
	res, err := s.db.Exec(`UPDATE integration_state SET auto = 0,
		disabled_at = CASE WHEN disabled = 0 THEN $1 ELSE disabled_at END, disabled = 1
		WHERE name = $2 AND (disabled = 0 OR auto = 1)`, now.Unix(), name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// List returns the state of every covered integration. NextAttempt is only set
// while now is before it.
func (s *Store) List(now time.Time) ([]State, error) {
	out := make([]State, 0, len(Names))
	for _, n := range Names {
		r, err := s.get(n)
		if err != nil {
			return nil, err
		}
		st := State{Name: n, Title: titles[n], Disabled: r.disabled, Auto: r.auto, Failures: r.failures,
			LastError: r.lastError, LastFailure: r.lastFailure, DisabledAt: r.disabledA}
		if r.next > 0 && r.failures > 0 && !r.disabled && now.Unix() < r.next {
			t := time.Unix(r.next, 0)
			st.NextAttempt = &t
		}
		out = append(out, st)
	}
	return out, nil
}

var (
	htmlDocRe   = regexp.MustCompile(`(?is)<(!doctype html|html)\b.*?(</html\s*>|$)`)
	htmlTitleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	spaceRe     = regexp.MustCompile(`\s+`)
)

// MaxErrorLen caps a compacted error.
const MaxErrorLen = 300

// Compact makes an error fit one line: an embedded HTML page (a proxy's error
// page) becomes its <title>, whitespace runs collapse into one space and the
// text is capped.
func Compact(s string) string {
	s = htmlDocRe.ReplaceAllStringFunc(s, func(doc string) string {
		if m := htmlTitleRe.FindStringSubmatch(doc); m != nil {
			if t := strings.TrimSpace(spaceRe.ReplaceAllString(m[1], " ")); t != "" {
				return t
			}
		}
		return "(HTML response)"
	})
	s = strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
	if r := []rune(s); len(r) > MaxErrorLen {
		s = strings.TrimSpace(string(r[:MaxErrorLen-1])) + "…"
	}
	return s
}
