// Package config loads and validates the gateway's JSON configuration.
//
// Provider keys are never written in the file: each one names an environment variable, so the
// secrets live in one env file (mode 0600) and the config can be read, copied and reviewed.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
)

// Format is a wire format that a client speaks and a provider serves.
type Format string

const (
	Chat      Format = "chat"      // OpenAI chat completions
	Messages  Format = "messages"  // Anthropic messages
	Responses Format = "responses" // OpenAI responses
)

// Formats lists every wire format the gateway serves.
var Formats = []Format{Chat, Messages, Responses}

// Strategies are the ways a combo orders its steps.
var Strategies = []string{"fallback", "round_robin", "sticky", "cheapest", "fastest", "smart", "fusion"}

type Config struct {
	Listen      string     `json:"listen"`
	AdminListen string     `json:"admin_listen"`
	Database    string     `json:"database"`
	KeepDays    int        `json:"keep_days"`
	Timeouts    Timeouts   `json:"timeouts"`
	Limits      Limits     `json:"limits"`
	Providers   []Provider `json:"providers"`
	Combos      []Combo    `json:"combos"`
	AgentKeys   []AgentKey `json:"agent_keys"`
	Orbit       Orbit      `json:"orbit"`
}

// Limits hold for every agent key, so that a leaked one can only do so much.
type Limits struct {
	// RequestsPerMinute is for a key that has no limit of its own.
	RequestsPerMinute int `json:"requests_per_minute"`
	// Concurrent is how many requests of one key may run at the same time.
	Concurrent int `json:"concurrent"`
}

type Timeouts struct {
	HeaderSeconds int `json:"header_seconds"`
	IdleSeconds   int `json:"idle_seconds"`
}

type Provider struct {
	Name string `json:"name"`
	// Endpoints maps a format to the base URL that serves it, the same base URL an SDK takes.
	Endpoints map[Format]string `json:"endpoints"`
	// Auth overrides how the key is sent: "bearer" or "x-api-key".
	Auth    string            `json:"auth,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// SessionHeader names a header that must carry a stable id per conversation.
	SessionHeader string  `json:"session_header,omitempty"`
	Keys          []Key   `json:"keys"`
	Models        []Model `json:"models,omitempty"`
	// MayTrain says the provider may use prompts to train. Unset counts as true.
	MayTrain *bool `json:"may_train,omitempty"`
	// Balance asks the provider's own balance API: "deepseek" or "openrouter".
	Balance string `json:"balance,omitempty"`
	// BalanceURL replaces the address of that API. The key is sent there.
	BalanceURL string `json:"balance_url,omitempty"`
	Disabled   bool   `json:"disabled,omitempty"`
	// Web marks a provider made on the Gateway page of Orbit.
	Web bool `json:"-"`
}

// Trains reports whether prompts sent to the provider may be used for training.
func (p *Provider) Trains() bool { return p.MayTrain == nil || *p.MayTrain }

type Key struct {
	Label  string `json:"label"`
	Env    string `json:"env"`
	Weight int    `json:"weight,omitempty"`

	Secret string `json:"-"`
	// Web marks a key added on the Gateway page. It arrives encrypted and has no env.
	Web bool `json:"-"`
}

// Model prices are in USD per million tokens, as typed by the owner from the provider's page.
type Model struct {
	Name       string   `json:"name"`
	PriceIn    *float64 `json:"price_in,omitempty"`
	PriceOut   *float64 `json:"price_out,omitempty"`
	CacheRead  *float64 `json:"price_cache_read,omitempty"`
	CacheWrite *float64 `json:"price_cache_write,omitempty"`
	// Context is how many tokens the model takes. A longer request goes to the other steps first.
	Context int `json:"context,omitempty"`
}

type Combo struct {
	Name     string `json:"name"`
	Strategy string `json:"strategy,omitempty"`
	// Match holds glob patterns of client model names this combo also answers, like "claude-*haiku*".
	Match []string `json:"match,omitempty"`
	Steps []Step   `json:"steps"`
	// Compact shortens long tool output before it is sent upstream. It changes what the model sees.
	Compact bool `json:"compact,omitempty"`
	// LightMaxChars is how long a request without tools or images may be for the "smart"
	// strategy to send it to the cheapest step first. 0 means 4000.
	LightMaxChars int `json:"light_max_chars,omitempty"`
}

type Step struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type AgentKey struct {
	Name string `json:"name"`
	// Hash is the hex SHA-256 of the key, made by `orbit-gateway key new`.
	Hash              string   `json:"hash"`
	Combos            []string `json:"combos,omitempty"`
	DailyBudgetUSD    float64  `json:"daily_budget_usd,omitempty"`
	RequestsPerMinute int      `json:"requests_per_minute,omitempty"`
	NoTraining        bool     `json:"require_no_training,omitempty"`
	Disabled          bool     `json:"disabled,omitempty"`
	// OverBudgetCombo serves a key that used its budget, instead of refusing it. Every model in
	// it must cost nothing.
	OverBudgetCombo string `json:"over_budget_combo,omitempty"`
}

// Orbit is where usage totals are sent. Empty URL turns the push off.
type Orbit struct {
	URL               string `json:"url,omitempty"`
	TokenEnv          string `json:"token_env,omitempty"`
	AccessIDEnv       string `json:"access_client_id_env,omitempty"`
	AccessSecretEnv   string `json:"access_client_secret_env,omitempty"`
	IntervalSeconds   int    `json:"interval_seconds,omitempty"`
	Token             string `json:"-"`
	AccessID, AccessS string `json:"-"`
}

// Load reads the file, fills defaults, resolves secrets through getenv and validates.
func Load(file string, getenv func(string) string) (*Config, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return Parse(b, getenv)
}

// Parse is Load for bytes.
func Parse(b []byte, getenv func(string) string) (*Config, error) {
	var c Config
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	def(&c.Listen, "127.0.0.1:8787")
	def(&c.AdminListen, "127.0.0.1:8788")
	def(&c.Database, "gateway.db")
	if c.KeepDays <= 0 {
		c.KeepDays = 30
	}
	if c.Timeouts.HeaderSeconds <= 0 {
		c.Timeouts.HeaderSeconds = 60
	}
	if c.Timeouts.IdleSeconds <= 0 {
		c.Timeouts.IdleSeconds = 180
	}
	if c.Limits.RequestsPerMinute <= 0 {
		c.Limits.RequestsPerMinute = 120
	}
	if c.Limits.Concurrent <= 0 {
		c.Limits.Concurrent = 16
	}
	if c.Orbit.IntervalSeconds < 60 {
		c.Orbit.IntervalSeconds = 900
	}
	for i := range c.Providers {
		for j := range c.Providers[i].Keys {
			k := &c.Providers[i].Keys[j]
			if k.Weight <= 0 {
				k.Weight = 1
			}
			k.Secret = strings.TrimSpace(getenv(k.Env))
		}
	}
	for i := range c.Combos {
		def(&c.Combos[i].Strategy, "fallback")
	}
	if c.Orbit.URL != "" {
		c.Orbit.Token = getenv(c.Orbit.TokenEnv)
		c.Orbit.AccessID = getenv(c.Orbit.AccessIDEnv)
		c.Orbit.AccessS = getenv(c.Orbit.AccessSecretEnv)
	}
	return &c, c.Validate()
}

func def(s *string, v string) {
	if *s == "" {
		*s = v
	}
}

func (c *Config) Validate() error {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	providers := map[string]*Provider{}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Name == "" || strings.Contains(p.Name, "/") {
			fail("provider %d: name is required and has no slash", i)
		}
		if providers[p.Name] != nil {
			fail("provider %q: listed twice", p.Name)
		}
		providers[p.Name] = p
		if len(p.Endpoints) == 0 {
			fail("provider %q: needs at least one endpoint", p.Name)
		}
		for f, raw := range p.Endpoints {
			if f != Chat && f != Messages && f != Responses {
				fail("provider %q: unknown format %q", p.Name, f)
			}
			if err := safeURL(raw); err != nil {
				fail("provider %q: %v", p.Name, err)
			}
		}
		if p.Auth != "" && p.Auth != "bearer" && p.Auth != "x-api-key" {
			fail("provider %q: auth is bearer or x-api-key", p.Name)
		}
		if p.Balance != "" {
			if BalanceURLs[p.Balance] == "" {
				fail("provider %q: balance is deepseek or openrouter", p.Name)
			} else if p.BalanceURL != "" {
				if err := safeURL(p.BalanceURL); err != nil {
					fail("provider %q: %v", p.Name, err)
				}
			}
		}
		if len(p.Keys) == 0 {
			fail("provider %q: needs at least one key", p.Name)
		}
		labels := map[string]bool{}
		for _, k := range p.Keys {
			if k.Label == "" || labels[k.Label] {
				fail("provider %q: every key needs its own label", p.Name)
			}
			labels[k.Label] = true
			if k.Web {
				continue
			}
			if k.Env == "" {
				fail("provider %q key %q: env is required", p.Name, k.Label)
			} else if k.Secret == "" && !p.Disabled {
				fail("provider %q key %q: %s is empty", p.Name, k.Label, k.Env)
			}
		}
	}

	combos := map[string]*Combo{}
	for i := range c.Combos {
		m := &c.Combos[i]
		if m.Name == "" || strings.Contains(m.Name, "/") {
			fail("combo %d: name is required and has no slash", i)
		}
		if combos[m.Name] != nil {
			fail("combo %q: listed twice", m.Name)
		}
		combos[m.Name] = m
		known := false
		for _, s := range Strategies {
			known = known || s == m.Strategy
		}
		if !known {
			fail("combo %q: strategy is one of %s", m.Name, strings.Join(Strategies, ", "))
		}
		for _, pat := range m.Match {
			if _, err := path.Match(pat, ""); err != nil {
				fail("combo %q: bad pattern %q", m.Name, pat)
			}
		}
		if len(m.Steps) == 0 {
			fail("combo %q: needs at least one step", m.Name)
		}
		if m.Strategy == "fusion" && len(m.Steps) < 3 {
			fail("combo %q: fusion needs at least two models and, last, the one that judges them", m.Name)
		}
		for _, s := range m.Steps {
			if providers[s.Provider] == nil || s.Model == "" {
				fail("combo %q: step needs a known provider and a model (got %q)", m.Name, s.Provider)
			}
		}
	}

	names := map[string]bool{}
	for _, a := range c.AgentKeys {
		if a.Name == "" || names[a.Name] {
			fail("agent key: every key needs its own name")
		}
		names[a.Name] = true
		if len(a.Hash) != 64 {
			fail("agent key %q: hash is the hex SHA-256 printed by `key new`", a.Name)
		}
		for _, n := range a.Combos {
			if combos[n] == nil {
				fail("agent key %q: unknown combo %q", a.Name, n)
			}
		}
		// A budget only holds when every model the key can reach has a price.
		if a.DailyBudgetUSD > 0 {
			if len(a.Combos) == 0 {
				fail("agent key %q: a budgeted key must list its combos", a.Name)
			}
			for _, n := range a.Combos {
				if m := combos[n]; m != nil {
					for _, s := range m.Steps {
						if p := providers[s.Provider]; p != nil && !p.priced(s.Model) {
							fail("agent key %q: budget needs a price for %s/%s", a.Name, s.Provider, s.Model)
						}
					}
				}
			}
		}
	}

	for _, a := range c.AgentKeys {
		if a.OverBudgetCombo == "" {
			continue
		}
		m := combos[a.OverBudgetCombo]
		if m == nil {
			fail("agent key %q: unknown combo %q", a.Name, a.OverBudgetCombo)
			continue
		}
		for _, s := range m.Steps {
			if p := providers[s.Provider]; p != nil && !p.free(s.Model) {
				fail("agent key %q: over_budget_combo must only hold models priced at 0, not %s/%s", a.Name, s.Provider, s.Model)
			}
		}
	}

	if host := c.AdminListen; !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "localhost:") && !strings.HasPrefix(host, "[::1]:") {
		fail("admin_listen must be a loopback address")
	}
	if c.Orbit.URL != "" {
		if err := safeURL(c.Orbit.URL); err != nil {
			fail("orbit: %v", err)
		}
		if c.Orbit.Token == "" {
			fail("orbit: the token variable is empty")
		}
	}
	return errors.Join(errs...)
}

// safeURL refuses a plain http address that is not on this machine: the key would be readable on the way.
func safeURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("bad URL %q", raw)
	}
	h := u.Hostname()
	if u.Scheme == "https" || (u.Scheme == "http" && (h == "127.0.0.1" || h == "localhost" || h == "::1")) {
		return nil
	}
	return fmt.Errorf("URL %q must use https", raw)
}

// Provider returns the provider with that name, or nil.
func (c *Config) Provider(name string) *Provider {
	for i := range c.Providers {
		if c.Providers[i].Name == name {
			return &c.Providers[i]
		}
	}
	return nil
}

// Model returns the listed model, or nil.
func (p *Provider) Model(name string) *Model {
	for i := range p.Models {
		if p.Models[i].Name == name {
			return &p.Models[i]
		}
	}
	return nil
}

func (p *Provider) priced(name string) bool {
	m := p.Model(name)
	return m != nil && m.PriceIn != nil && m.PriceOut != nil
}

// BalanceURLs are the documented balance endpoints.
var BalanceURLs = map[string]string{
	"deepseek":   "https://api.deepseek.com/user/balance",
	"openrouter": "https://openrouter.ai/api/v1/key",
}

func (p *Provider) free(model string) bool {
	m := p.Model(model)
	return m != nil && m.PriceIn != nil && m.PriceOut != nil && *m.PriceIn == 0 && *m.PriceOut == 0 &&
		(m.CacheRead == nil || *m.CacheRead == 0) && (m.CacheWrite == nil || *m.CacheWrite == 0)
}
