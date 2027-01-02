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

	"github.com/adityahimaone/orbit-gateway/internal/balance"
	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/control"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/router"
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
	Balances  any        `json:"balances"`
	// Recent holds the last requests: names, counts and times only.
	Recent any `json:"recent"`
	// GatewayID is set when the owner allowed changes from Orbit, with what they changed.
	GatewayID string `json:"gateway_id"`
	// SealKey is the public key that the Gateway page encrypts new provider keys to.
	SealKey string `json:"seal_key,omitempty"`
	// KeyMeta says that agent keys may carry a hint and a date: older gateways refuse them.
	KeyMeta bool `json:"key_meta"`
	// Checks says that Orbit may ask for a test of a provider's keys and its list of models, and
	// that models may carry a context length.
	Checks bool `json:"checks"`
	// Problems are keys that need the owner, and Down the combos that answer nobody.
	Problems  []router.Trouble   `json:"problems"`
	Down      []router.Down      `json:"down"`
	Overrides *control.Overrides `json:"overrides,omitempty"`
	// Refused counts requests without a good key in the last hour. DefaultRPM holds for a key
	// without a limit of its own.
	Refused    server.Refused `json:"refused"`
	DefaultRPM int            `json:"default_rpm"`
}

type Provider struct {
	Name    string   `json:"name"`
	Formats []string `json:"formats"`
	Keys    int      `json:"keys"`
	// Endpoints and KeyLabels let the Gateway page add keys. Web marks a provider made there.
	Endpoints map[config.Format]string `json:"endpoints"`
	KeyLabels []string                 `json:"key_labels"`
	Web       bool                     `json:"web,omitempty"`
	MayTrain  bool                     `json:"may_train"`
	Disabled  bool                     `json:"disabled"`
	Models    []Model                  `json:"models"`
}

// Model is a model of a provider with the prices from the config, when it has them.
type Model struct {
	Name     string   `json:"name"`
	PriceIn  *float64 `json:"price_in,omitempty"`
	PriceOut *float64 `json:"price_out,omitempty"`
	Context  int      `json:"context,omitempty"`
}

type Combo struct {
	Name     string        `json:"name"`
	Strategy string        `json:"strategy"`
	Steps    []config.Step `json:"steps"`
	Compact  bool          `json:"compact"`
}

type AgentKey struct {
	Name           string  `json:"name"`
	DailyBudgetUSD float64 `json:"daily_budget_usd"`
	SpentTodayUSD  float64 `json:"spent_today_usd"`
	Disabled       bool    `json:"disabled"`
	RPM            int     `json:"requests_per_minute"`
	Hint           string  `json:"hint,omitempty"`
	CreatedAt      int64   `json:"created_at,omitempty"`
	// Places are the countries it was used from, the first one first.
	Places []ledger.Place `json:"places,omitempty"`
}

// Build collects a report from the running server.
func Build(ctx context.Context, s *server.Server, version string) (*Report, error) {
	return BuildWith(ctx, s, version, balance.Fetch(ctx, s.Config()))
}

// BuildWith is Build with balances the caller already has, so that no provider is asked again.
func BuildWith(ctx context.Context, s *server.Server, version string, balances any) (*Report, error) {
	c := s.Config()
	// Two days, so the last requests before midnight are not left behind.
	days, err := s.Ledger.Days(ctx, 2)
	if err != nil {
		return nil, err
	}
	r := &Report{At: time.Now().Unix(), Version: version, KeyMeta: true, Checks: true, Days: days, Cooling: s.State.Health(),
		Providers: []Provider{}, Combos: []Combo{}, AgentKeys: []AgentKey{}}
	r.Refused, r.DefaultRPM = s.Refused(), c.Limits.RequestsPerMinute
	r.Problems, r.Down = s.State.Needs()
	for i := range c.Providers {
		p := &c.Providers[i]
		formats := []string{}
		for _, f := range config.Formats {
			if _, ok := p.Endpoints[f]; ok {
				formats = append(formats, string(f))
			}
		}
		models := []Model{}
		for _, m := range p.Models {
			models = append(models, Model{m.Name, m.PriceIn, m.PriceOut, m.Context})
		}
		labels := []string{}
		for _, k := range p.Keys {
			labels = append(labels, k.Label)
		}
		r.Providers = append(r.Providers, Provider{Name: p.Name, Formats: formats, Keys: len(p.Keys), Endpoints: p.Endpoints,
			KeyLabels: labels, Web: p.Web, MayTrain: p.Trains(), Disabled: p.Disabled, Models: models})
	}
	for _, m := range c.Combos {
		r.Combos = append(r.Combos, Combo{m.Name, m.Strategy, m.Steps, m.Compact})
	}
	for _, a := range c.AgentKeys {
		spent, err := s.Ledger.Spent(ctx, a.Name)
		if err != nil {
			return nil, err
		}
		r.AgentKeys = append(r.AgentKeys, AgentKey{Name: a.Name, DailyBudgetUSD: a.DailyBudgetUSD, SpentTodayUSD: spent, Disabled: a.Disabled, RPM: a.RequestsPerMinute, Places: s.Places(&a)})
	}
	r.Balances = balances
	if r.Recent, err = s.Ledger.Recent(ctx, 100); err != nil {
		return nil, err
	}
	files := control.At(c.Database)
	if owner, err := control.ReadOwner(files.Owner); err == nil {
		r.GatewayID = owner.ID
		r.SealKey, _ = files.PublicKey()
	}
	if o, err := files.Read(); err == nil && o.At > 0 {
		r.Overrides = &o
		for i := range r.AgentKeys {
			k := o.Keys[r.AgentKeys[i].Name]
			r.AgentKeys[i].Hint, r.AgentKeys[i].CreatedAt = k.Hint, k.CreatedAt
		}
	}
	return r, nil
}

var client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Send posts one report.
func Send(ctx context.Context, o config.Orbit, r *Report) error {
	return post(ctx, o, "/api/agent/gateway", r, nil)
}

// Result says what became of a change.
type Result struct {
	ID    int64  `json:"id"`
	Error string `json:"error"`
}

// Asked is what Orbit wants next.
type Asked struct {
	Change *control.Change `json:"change"`
	// Check names a provider to test. It needs no signature: a test uses the keys as the config
	// already does, changes no setting and answers with names and numbers only.
	Check string `json:"check"`
}

// Poll hands over the result of the last change, if any, and returns what is wanted next.
func Poll(ctx context.Context, o config.Orbit, gateway string, done *Result) (Asked, error) {
	var out Asked
	err := post(ctx, o, "/api/agent/gateway/change", map[string]any{"gateway_id": gateway, "result": done}, &out)
	return out, err
}

// SendCheck hands over what a test of a provider found.
func SendCheck(ctx context.Context, o config.Orbit, c *server.Checked) error {
	return post(ctx, o, "/api/agent/gateway/check", c, nil)
}

func post(ctx context.Context, o config.Orbit, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.URL, "/")+path, bytes.NewReader(b))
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
	answer := io.LimitReader(res.Body, 1<<18)
	defer func() { _, _ = io.Copy(io.Discard, answer) }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("orbit: status %d", res.StatusCode)
	}
	if out != nil && json.NewDecoder(answer).Decode(out) != nil {
		return fmt.Errorf("orbit: unreadable answer")
	}
	return nil
}
