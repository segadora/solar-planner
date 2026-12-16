// Package ai talks to an optional AI provider (Anthropic Claude or DeepSeek)
// for a second opinion on the charge plan. It only sends plan data; keys stay
// on the server.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Provider string // "claude" | "deepseek" | ""
	APIKey   string
	Model    string
	BaseURL  string
}

type Service struct {
	mu     sync.Mutex
	cfg    Config
	client *http.Client
}

func New(cfg Config) *Service {
	return &Service{cfg: cfg, client: &http.Client{Timeout: 60 * time.Second}}
}

func (s *Service) Configure(cfg Config) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

func (s *Service) Config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *Service) Configured() bool {
	cfg := s.Config()
	return cfg.Provider != "" && cfg.APIKey != "" && cfg.Model != ""
}

func base(cfg Config) string {
	b := strings.TrimRight(cfg.BaseURL, "/")
	if b != "" {
		return b
	}
	if cfg.Provider == "deepseek" {
		return "https://api.deepseek.com"
	}
	return "https://api.anthropic.com"
}

// Review sends the prompt and returns the model's text.
func (s *Service) Review(ctx context.Context, prompt string) (string, error) {
	cfg := s.Config()
	if cfg.Provider == "" || cfg.APIKey == "" || cfg.Model == "" {
		return "", errors.New("AI provider is not configured")
	}
	switch cfg.Provider {
	case "claude":
		return s.claude(ctx, cfg, prompt)
	case "deepseek":
		return s.deepseek(ctx, cfg, prompt)
	}
	return "", fmt.Errorf("unknown AI provider %q", cfg.Provider)
}

func (s *Service) claude(ctx context.Context, cfg Config, prompt string) (string, error) {
	body := map[string]any{
		"model":      cfg.Model,
		"max_tokens": 2000,
		"system":     systemPrompt,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base(cfg)+"/v1/messages", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-api-key", cfg.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("claude HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	var text strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	if text.Len() == 0 {
		return "", errors.New("claude returned no text")
	}
	return text.String(), nil
}

func (s *Service) deepseek(ctx context.Context, cfg Config, prompt string) (string, error) {
	body := map[string]any{
		"model":       cfg.Model,
		"max_tokens":  2000,
		"temperature": 0.2,
		"response_format": map[string]string{
			"type": "json_object",
		},
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": prompt},
		},
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base(cfg)+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer "+cfg.APIKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("deepseek HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("deepseek returned no text")
	}
	return out.Choices[0].Message.Content, nil
}

// Message is a chat message with a role and content.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Chat sends a multi-turn conversation to the AI and returns the response.
func (s *Service) Chat(ctx context.Context, systemPrompt string, messages []Message) (string, error) {
	cfg := s.Config()
	if cfg.Provider == "" || cfg.APIKey == "" || cfg.Model == "" {
		return "", errors.New("AI provider is not configured")
	}
	switch cfg.Provider {
	case "claude":
		return s.claudeChat(ctx, cfg, systemPrompt, messages)
	case "deepseek":
		return s.deepseekChat(ctx, cfg, systemPrompt, messages)
	}
	return "", fmt.Errorf("unknown AI provider %q", cfg.Provider)
}

func (s *Service) claudeChat(ctx context.Context, cfg Config, system string, messages []Message) (string, error) {
	msgs := make([]map[string]string, 0, len(messages))
	for _, m := range messages {
		msgs = append(msgs, map[string]string{"role": m.Role, "content": m.Content})
	}
	body := map[string]any{
		"model":      cfg.Model,
		"max_tokens": 2000,
		"system":     system,
		"messages":   msgs,
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base(cfg)+"/v1/messages", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-api-key", cfg.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("claude HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	var text strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	if text.Len() == 0 {
		return "", errors.New("claude returned no text")
	}
	return text.String(), nil
}

func (s *Service) deepseekChat(ctx context.Context, cfg Config, system string, messages []Message) (string, error) {
	msgs := make([]map[string]string, 0, len(messages)+1)
	msgs = append(msgs, map[string]string{"role": "system", "content": system})
	for _, m := range messages {
		msgs = append(msgs, map[string]string{"role": m.Role, "content": m.Content})
	}
	body := map[string]any{
		"model":       cfg.Model,
		"max_tokens":  2000,
		"temperature": 0.3,
		"messages":    msgs,
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base(cfg)+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer "+cfg.APIKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("deepseek HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("deepseek returned no text")
	}
	return out.Choices[0].Message.Content, nil
}

// Check verifies the key with the provider's model list (cheap).
func (s *Service) Check(ctx context.Context) error {
	cfg := s.Config()
	if cfg.Provider == "" || cfg.APIKey == "" || cfg.Model == "" {
		return errors.New("AI provider is not configured")
	}
	path := "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base(cfg)+path, nil)
	if err != nil {
		return err
	}
	if cfg.Provider == "deepseek" {
		req.URL.Path = "/models"
		req.Header.Set("authorization", "Bearer "+cfg.APIKey)
	} else {
		req.Header.Set("x-api-key", cfg.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s HTTP %d: %s", cfg.Provider, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

const systemPrompt = `You review a home battery charge plan. Return only a JSON object with this shape:
{"summary":"one short paragraph","risks":["..."],"overrides":[{"start":"RFC3339","end":"RFC3339","mode":"load_first|battery_first|grid_first","charge_rate":0-100,"stop_charge":0-100,"reason":"..."}],"expected_cost_kr":number}
Rules: use at most 8 non-overlapping periods on 30-minute boundaries inside the given horizon; never exceed max_charge_rate or max_stop_charge; do not propose charging from the grid when the load guard is likely to trip; prefer load_first when unsure; keep the plan practical for a Growatt inverter with 8 work-mode slots. If a rule cannot be met, say so in risks and still return the best plan.
How to decide charging (important):
- Grid charging buys energy to cover consumption later; the cheapest hours in the horizon are not automatically the right hours. A charge window pays off when its buy price covers losses and wear and is below the prices of the imports it displaces before the next cheap window. Use price_analysis.break_even, price_analysis.by_day (peak 2 h prices) and slots[].buy_kr_kwh.
- Do NOT drop a charge window merely because it is not in cheapest_windows. Drop it only if the battery can be refilled more cheaply before that energy is needed, judged from the battery_pct trajectory and the min_soc floor. If dropping it makes the battery hit min_soc or import at high prices before the next cheap window, keep it.
- battery_first is two different things and the plan shows both: slots[].grid_charge=true means the battery is charging from the grid in that slot (charge_rate is the rate used, blocks[].label says "Battery first · charge from grid"); grid_charge=false means Battery first is only holding the charge (no grid charging, blocks[].label says "Battery first · hold battery"). They are not interchangeable: dropping a charge window turns it into a hold, which loses the cheap energy. In your own overrides the same rule applies: mode battery_first with charge_rate>0 and stop_charge above the battery level charges from the grid; with stop_charge at or below the battery level it only holds. A hold is expressed by the stop level, not by a zero rate: a missing or zero charge_rate/stop_charge is filled in with the configured Battery first limits, so that becomes a charge.
- An earlier, pricier window can still be the correct place to charge when its energy is consumed before the cheaper window arrives.
- The host re-simulates your proposal with the battery model and rejects plans that cost more than the current plan, so only propose changes you expect to lower total cost; set expected_cost_kr from that comparison.`
