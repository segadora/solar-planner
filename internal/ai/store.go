package ai

import (
	"database/sql"
	"encoding/json"
	"time"
)

type Override struct {
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Mode       string    `json:"mode"`
	ChargeRate float64   `json:"charge_rate"`
	StopCharge float64   `json:"stop_charge"`
	Reason     string    `json:"reason"`

	// Filled by the host after simulating the proposal; not part of what the
	// model returns. They describe what the period actually does to the plan
	// so the UI can show it instead of an empty row. GridKWh is the net import
	// (import − export) over the period; a cost delta is deliberately not
	// included because a period's cost inside its own window says nothing
	// about what it does to the rest of the horizon.
	//
	// Pointers so "not measured" (reviews stored before these fields existed)
	// stays distinguishable from a real 0, e.g. an empty battery or a period
	// that neither imports nor exports.
	SOCStart *float64 `json:"soc_start,omitempty"`
	SOCEnd   *float64 `json:"soc_end,omitempty"`
	GridKWh  *float64 `json:"grid_kwh,omitempty"`
}

type Suggestion struct {
	Summary        string     `json:"summary"`
	Risks          []string   `json:"risks"`
	Overrides      []Override `json:"overrides"`
	ExpectedCostKR float64    `json:"expected_cost_kr"`
}

type Review struct {
	ID         int64
	CreatedAt  time.Time
	Status     string // running | ok | error
	Provider   string
	Model      string
	Summary    string
	Suggestion *Suggestion
	Error      string
	AppliedAt  time.Time
}

type Store struct {
	db *sql.DB
}

// NewStore wraps db; the table comes from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// Start inserts a running review and returns its ID.
func (s *Store) Start(provider, model string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`INSERT INTO ai_review (created_at, status, provider, model)
		VALUES ($1, 'running', $2, $3) RETURNING id`, time.Now().Unix(), provider, model).Scan(&id)
	return id, err
}

func (s *Store) Finish(id int64, sug *Suggestion, err error) error {
	if err != nil {
		_, e := s.db.Exec(`UPDATE ai_review SET status='error', error=$1 WHERE id=$2`, err.Error(), id)
		return e
	}
	raw, e := json.Marshal(sug)
	if e != nil {
		return e
	}
	_, e = s.db.Exec(`UPDATE ai_review SET status='ok', summary=$1, suggestion=$2, error='' WHERE id=$3`,
		sug.Summary, string(raw), id)
	return e
}

func (s *Store) Applied(id int64) error {
	_, err := s.db.Exec(`UPDATE ai_review SET applied_at=$1 WHERE id=$2`, time.Now().Unix(), id)
	return err
}

func (s *Store) Dismiss(id int64) error {
	_, err := s.db.Exec(`UPDATE ai_review SET status='dismissed' WHERE id=$1`, id)
	return err
}

// DismissApplied dismisses every applied review that isn't dismissed yet.
func (s *Store) DismissApplied() error {
	_, err := s.db.Exec(`UPDATE ai_review SET status='dismissed' WHERE applied_at IS NOT NULL AND status != 'dismissed'`)
	return err
}

func (s *Store) Get(id int64) (*Review, error) {
	row := s.db.QueryRow(`SELECT id, created_at, status, provider, model, summary, suggestion, error, applied_at
		FROM ai_review WHERE id=$1`, id)
	return scanReview(row)
}

func (s *Store) Latest() (*Review, error) {
	// Dismissed reviews (including a dismissed applied plan) stay in the
	// table for the log but are not the review shown in the planner card.
	row := s.db.QueryRow(`SELECT id, created_at, status, provider, model, summary, suggestion, error, applied_at
		FROM ai_review WHERE status != 'dismissed'
		ORDER BY id DESC LIMIT 1`)
	return scanReview(row)
}

func scanReview(row *sql.Row) (*Review, error) {
	var (
		r                     Review
		at                    int64
		app                   sql.NullInt64
		provider, model       sql.NullString
		summary, sug, errText sql.NullString
	)
	if err := row.Scan(&r.ID, &at, &r.Status, &provider, &model, &summary, &sug, &errText, &app); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	r.CreatedAt = time.Unix(at, 0)
	r.Provider, r.Model, r.Summary, r.Error = provider.String, model.String, summary.String, errText.String
	if app.Valid && app.Int64 > 0 {
		r.AppliedAt = time.Unix(app.Int64, 0)
	}
	if sug.Valid && sug.String != "" {
		var s Suggestion
		if err := json.Unmarshal([]byte(sug.String), &s); err == nil {
			r.Suggestion = &s
		}
	}
	return &r, nil
}
