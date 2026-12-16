package recorder

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// maxDays keeps a typo from becoming a 27-year retention.
const maxDays = 36500

// Retention says how long each tier is kept. 0 = forever (not for RecentDays).
type Retention struct {
	RecentDays  int `json:"recent_days"`  // full-resolution rows, min 1
	ArchiveDays int `json:"archive_days"` // compressed hours, 0 = forever
	MinuteDays  int `json:"minute_days"`  // 1-minute roll-ups, 0 = forever
}

// DefaultRetention keeps two weeks at full resolution, everything else forever.
var DefaultRetention = Retention{RecentDays: 14}

// Settings is what the settings page edits. It is a row of its own
// (recorder_settings), not part of the recording's tables, so it survives
// deleting the recording.
//
// history_source is gone: the planner's history always comes from the
// recorder. A row saved while the setting existed still loads — the unknown
// field is ignored — and the next save drops it.
type Settings struct {
	Retention Retention `json:"retention"`
}

// Defaults are the settings of a fresh install.
func Defaults() Settings {
	return Settings{Retention: DefaultRetention}
}

// Validate reports the first thing wrong with s.
func (s Settings) Validate() error {
	r := s.Retention
	switch {
	case r.RecentDays < 1:
		return errors.New("recent_days must be at least 1")
	case r.ArchiveDays < 0 || r.MinuteDays < 0:
		return errors.New("archive_days and minute_days must be 0 (keep forever) or more")
	case r.RecentDays > maxDays || r.ArchiveDays > maxDays || r.MinuteDays > maxDays:
		return fmt.Errorf("retention can be at most %d days", maxDays)
	case r.MinuteDays != 0 && r.MinuteDays < r.RecentDays:
		return errors.New("minute_days must be 0 (keep forever) or at least recent_days: the planner reads the minute tier, so a shorter one would cut its history while full resolution is kept")
	case r.ArchiveDays != 0 && r.ArchiveDays < r.RecentDays:
		return errors.New("archive_days must be 0 (keep forever) or at least recent_days, or the archive is deleted before the samples it holds")
	}
	return nil
}

// FromForm applies the posted fields to cur. A field that is absent keeps its
// value; one that is present must be valid.
func FromForm(f url.Values, cur Settings) (Settings, error) {
	for _, field := range []struct {
		name string
		dst  *int
	}{
		{"recent_days", &cur.Retention.RecentDays},
		{"archive_days", &cur.Retention.ArchiveDays},
		{"minute_days", &cur.Retention.MinuteDays},
	} {
		if !f.Has(field.name) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(f.Get(field.name)))
		if err != nil {
			return cur, fmt.Errorf("%s must be a whole number of days", field.name)
		}
		*field.dst = n
	}
	if err := cur.Validate(); err != nil {
		return cur, err
	}
	return cur, nil
}

// SettingsStore keeps Settings in the recorder_settings row.
type SettingsStore struct{ db *sql.DB }

// NewSettingsStore reads and writes the settings in db, whose migrations
// created the table. The error is always nil; it stays in the signature for
// the callers.
func NewSettingsStore(db *sql.DB) (*SettingsStore, error) {
	return &SettingsStore{db: db}, nil
}

// Load returns the saved settings, or the defaults when nothing is saved.
// Fields missing from an older row take their default. When the saved row
// cannot be read, is corrupt or no longer valid, the error says so and the
// returned settings are the defaults, so a caller that shows or replaces them
// (the settings card) has something usable.
func (s *SettingsStore) Load() (Settings, error) {
	var raw string
	err := s.db.QueryRow(`SELECT settings FROM recorder_settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Defaults(), nil
	}
	if err != nil {
		return Defaults(), err
	}
	set := Defaults()
	if err := json.Unmarshal([]byte(raw), &set); err != nil {
		return Defaults(), fmt.Errorf("recorder settings: %w", err)
	}
	if err := set.Validate(); err != nil {
		return Defaults(), fmt.Errorf("saved recorder settings: %w", err)
	}
	return set, nil
}

// Save validates and stores set.
func (s *SettingsStore) Save(set Settings) error {
	if err := set.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO recorder_settings (id, settings) VALUES (1, $1)
		ON CONFLICT (id) DO UPDATE SET settings = EXCLUDED.settings`, string(raw))
	return err
}
