package zaptec

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"solar-planner/internal/charger"
)

// Source is one installation's chargers as the generic charger.Source, for
// cmd/zaptec-bridge.
type Source struct {
	client       *Client
	installation string

	mu     sync.Mutex
	paused map[string]bool // the pause flag at the last list
}

var _ charger.Source = (*Source)(nil)

func NewSource(c *Client, installationID string) *Source {
	return &Source{client: c, installation: installationID}
}

// Chargers lists the installation's chargers with their live power and pause
// state: one extra request each, best effort.
func (s *Source) Chargers(ctx context.Context) ([]charger.Charger, error) {
	list, err := s.client.Chargers(ctx, s.installation)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("zaptec: no chargers found in installation %s for this account", s.installation)
	}
	out := make([]charger.Charger, len(list))
	paused := map[string]bool{}
	for i, c := range list {
		// Zaptec's operating modes are the generic ones.
		out[i] = charger.Charger{ID: c.ID, Name: c.Name, OperatingMode: c.OperatingMode, IsOnline: c.IsOnline}
		st, err := s.client.State(ctx, c.ID)
		if err != nil {
			continue
		}
		out[i].PowerW = st.PowerW
		if st.PausedOK {
			p := st.Paused
			out[i].Paused, paused[c.ID] = &p, p
		}
	}
	s.mu.Lock()
	s.paused = paused
	s.mu.Unlock()
	return out, nil
}

// Command pauses, or starts: Resume for a paused charger, Approve for one
// waiting for its charge request to be authorized (resuming that is rejected).
func (s *Source) Command(ctx context.Context, id, action string) error {
	cmd := ChargePause
	if action == charger.Resume {
		s.mu.Lock()
		read := s.paused != nil
		s.mu.Unlock()
		if !read {
			if _, err := s.Chargers(ctx); err != nil {
				return err
			}
		}
		s.mu.Lock()
		cmd = ChargeAuthorize
		if s.paused[id] {
			cmd = ChargeResume
		}
		s.mu.Unlock()
	}
	err := s.client.Command(ctx, id, cmd)
	if errors.Is(err, ErrNoOp) {
		return fmt.Errorf("%w: %w", charger.ErrNoOp, err)
	}
	return err
}
