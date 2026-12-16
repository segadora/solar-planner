package zaptec

import (
	"context"
	"errors"
	"net/url"
	"time"
)

// EnergyPoint is one reading during a session: the energy delivered so far.
type EnergyPoint struct {
	At  time.Time
	KWh float64 // cumulative since the session started
}

// Session is one completed (archived) charging session.
type Session struct {
	ID, ChargerID string
	Start, End    time.Time
	KWh           float64
	Details       []EnergyPoint // empty when the archive has no readings
	// Void marks a session that was replaced by a corrected one: it holds no
	// energy of its own.
	Void bool
}

// ArchivedSessions lists the installation's completed sessions whose END is
// in [from, to), following the archive's cursor pages. A session that is
// still running is not archived yet. The archive needs the owner role on
// the installation.
func (c *Client) ArchivedSessions(ctx context.Context, installationID string, from, to time.Time) ([]Session, error) {
	var out []Session
	cursor := ""
	for page := 0; page < 50; page++ {
		q := url.Values{
			"InstallationId": {installationID},
			"From":           {from.UTC().Format(time.RFC3339)},
			"To":             {to.UTC().Format(time.RFC3339)},
			"PageSize":       {"200"},
		}
		if cursor != "" {
			q.Set("Cursor", cursor)
		}
		var res struct {
			HasMore bool   `json:"hasMore"`
			Cursor  string `json:"cursor"`
			// GetArchivedSessionsResponse names the page "sessions" (the
			// other list endpoints say "data").
			Data []struct {
				ID            string     `json:"id"`
				ChargerID     string     `json:"chargerId"`
				Start         time.Time  `json:"startDateTime"`
				End           *time.Time `json:"endDateTime"`
				Energy        float64    `json:"energy"`
				ReplacedBy    string     `json:"replacedBySessionId"`
				Voided        bool       `json:"voided"`
				EnergyDetails []struct {
					Timestamp time.Time `json:"timestamp"`
					Energy    float64   `json:"energy"`
				} `json:"energyDetails"`
			} `json:"sessions"`
		}
		if err := c.get(ctx, "/api/sessions/archived", q, &res); err != nil {
			return nil, err
		}
		for _, d := range res.Data {
			s := Session{ID: d.ID, ChargerID: d.ChargerID, Start: d.Start, KWh: d.Energy, Void: d.Voided || d.ReplacedBy != ""}
			s.End = d.Start
			if d.End != nil {
				s.End = *d.End
			}
			for _, p := range d.EnergyDetails {
				s.Details = append(s.Details, EnergyPoint{At: p.Timestamp, KWh: p.Energy})
			}
			out = append(out, s)
		}
		if !res.HasMore {
			return out, nil
		}
		if res.Cursor == "" {
			return nil, errors.New("zaptec: archived sessions: more pages but no cursor")
		}
		cursor = res.Cursor
	}
	return nil, errors.New("zaptec: archived sessions: too many pages")
}

// EnergyIn is the part of a session's energy delivered in [from, to). With
// readings it is the difference of the cumulative energy at the two edges
// (the last reading at or before each); without, the session's energy is
// shared out by time.
func EnergyIn(s Session, from, to time.Time) float64 {
	if s.Void || s.KWh <= 0 {
		return 0
	}
	lo, hi := maxTime(from, s.Start), minTime(to, s.End)
	if !s.End.After(s.Start) {
		// An instant session: all of it or nothing.
		if !s.Start.Before(from) && s.Start.Before(to) {
			return s.KWh
		}
		return 0
	}
	if !hi.After(lo) {
		return 0
	}
	if len(s.Details) == 0 {
		return s.KWh * float64(hi.Sub(lo)) / float64(s.End.Sub(s.Start))
	}
	at := func(t time.Time) float64 {
		if !t.Before(s.End) {
			return s.KWh
		}
		v := 0.0
		for _, p := range s.Details {
			if p.At.After(t) {
				break
			}
			v = p.KWh
		}
		return v
	}
	return max(0, at(hi)-at(lo))
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
