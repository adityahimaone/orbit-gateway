// Package push sends totals to Orbit. It sends counts and names only: never a provider key, an
// agent key, a prompt or an answer.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/server"
)

// Report is what Orbit receives. Days are replaced, not added, so a repeated push is harmless.
type Report struct {
	At        int64      `json:"at"`
	Version   string     `json:"version"`
	Providers []Provider `json:"providers"`
	Combos    []Combo    `json:"combos"`
	AgentKeys []AgentKey `json:"agent_keys"`
	Days      any        `json:"days"`
	Cooling   any        `json:"cooling"`
}

type Provider struct {
	Name     string   `json:"name"`
	Formats  []string `json:"formats"`
	Keys     int      `json:"keys"`
	MayTrain bool     `json:"may_train"`
	Disabled bool     `json:"disabled"`
}

type Combo struct {
	Name     string        `json:"name"`
	Strategy string        `json:"strategy"`
	Steps    []config.Step `json:"steps"`
}

type AgentKey struct {
	Name           string  `json:"name"`
	DailyBudgetUSD float64 `json:"daily_budget_usd"`
	SpentTodayUSD  float64 `json:"spent_today_usd"`
	Disabled       bool    `json:"disabled"`
}

// Build collects a report from the running server.
func Build(ctx context.Context, s *server.Server, version string) (*Report, error) {
	c := s.Config()
	// Two days, so the last requests before midnight are not left behind.
	days, err := s.Ledger.Days(ctx, 2)
	if err != nil {
		return nil, err
	}
	r := &Report{At: time.Now().Unix(), Version: version, Days: days, Cooling: s.State.Health(),
		Providers: []Provider{}, Combos: []Combo{}, AgentKeys: []AgentKey{}}
	for i := range c.Providers {
		p := &c.Providers[i]
		formats := []string{}
		for _, f := range config.Formats {
			if _, ok := p.Endpoints[f]; ok {
				formats = append(formats, string(f))
			}
		}
		r.Providers = append(r.Providers, Provider{p.Name, formats, len(p.Keys), p.Trains(), p.Disabled})
	}
	for _, m := range c.Combos {
		r.Combos = append(r.Combos, Combo{m.Name, m.Strategy, m.Steps})
	}
	for _, a := range c.AgentKeys {
		spent, err := s.Ledger.Spent(ctx, a.Name)
		if err != nil {
			return nil, err
		}
		r.AgentKeys = append(r.AgentKeys, AgentKey{a.Name, a.DailyBudgetUSD, spent, a.Disabled})
	}
	return r, nil
}

var client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Send posts one report.
func Send(ctx context.Context, o config.Orbit, r *Report) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.URL, "/")+"/api/agent/gateway", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.Token)
	if o.AccessID != "" {
		req.Header.Set("CF-Access-Client-Id", o.AccessID)
		req.Header.Set("CF-Access-Client-Secret", o.AccessS)
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("orbit unreachable")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("orbit: status %d", res.StatusCode)
	}
	return nil
}
