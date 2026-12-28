// Package carstate is how a car's bridge reports to solar-planner.
package carstate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Reading is the body of PUT /api/cars/{id}/state.
type Reading struct {
	SOC    *float64   `json:"soc,omitempty"`
	SOCAt  *time.Time `json:"soc_at,omitempty"`
	MaxSOC float64    `json:"max_soc,omitempty"`
}

// Push sends a car's state to url, /api/cars/{id}/state.
func Push(ctx context.Context, url string, r Reading) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("solar-planner: HTTP %d: %s", res.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}
