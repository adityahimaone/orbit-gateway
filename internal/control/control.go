package control

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func hexOf(b []byte) string { return hex.EncodeToString(b) }

// Overrides is all that Orbit may change. Addresses, provider keys and the settings of the agent
// keys in the config file that decide who may use a provider that trains stay in that file, which
// only this machine can write.
type Overrides struct {
	// At is when it was signed. An older one is never applied again.
	At        int64               `json:"at"`
	Providers map[string]Provider `json:"providers,omitempty"`
	Agents    map[string]Agent    `json:"agents,omitempty"`
	Combos    map[string]Combo    `json:"combos,omitempty"`
	// Keys are agent keys made on the Gateway page. Only their hashes ever leave the browser.
	Keys map[string]Key `json:"keys,omitempty"`
}

// Key is an agent key made in Orbit.
type Key struct {
	Hash       string   `json:"hash"`
	Combos     []string `json:"combos,omitempty"`
	NoTraining bool     `json:"require_no_training,omitempty"`
}

type Provider struct {
	Disabled bool `json:"disabled"`
}

type Agent struct {
	Disabled          bool    `json:"disabled"`
	DailyBudgetUSD    float64 `json:"daily_budget_usd"`
	RequestsPerMinute int     `json:"requests_per_minute"`
}

type Combo struct {
	Strategy string        `json:"strategy"`
	Steps    []config.Step `json:"steps"`
	// Compact is the token saver. Left out, the config file decides.
	Compact *bool `json:"compact,omitempty"`
}

// Files are where the owner and the applied settings are kept: next to the database.
type Files struct{ Owner, Overrides string }

// At returns the files for a database path.
func At(database string) Files {
	dir := filepath.Dir(database)
	return Files{filepath.Join(dir, "owner.json"), filepath.Join(dir, "control.json")}
}

// Read returns the applied settings, empty when nothing was ever changed.
func (f Files) Read() (Overrides, error) {
	var o Overrides
	b, err := os.ReadFile(f.Overrides)
	if errors.Is(err, fs.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	return o, json.Unmarshal(b, &o)
}

// Load reads the config file and lays the settings from Orbit over it. Settings that no longer
// fit the file are an error, never silently dropped: dropping one could switch a key back on.
func Load(file string, getenv func(string) string) (*config.Config, error) {
	c, err := config.Load(file, getenv)
	if err != nil {
		return nil, err
	}
	o, err := At(c.Database).Read()
	if err != nil {
		return nil, err
	}
	return c, Apply(c, o)
}

// Apply changes the config and checks it again. Names the file no longer has are ignored.
func Apply(c *config.Config, o Overrides) error {
	for i := range c.Providers {
		if p, ok := o.Providers[c.Providers[i].Name]; ok {
			c.Providers[i].Disabled = p.Disabled
		}
	}
	made := make([]string, 0, len(o.Keys))
	for n := range o.Keys {
		made = append(made, n)
	}
	slices.Sort(made)
	for _, n := range made {
		k := o.Keys[n]
		if h, err := hex.DecodeString(k.Hash); err != nil || len(h) != 32 {
			return errors.New("agent key " + n + ": not a hash")
		}
		// A name the file has too is an error below, never a silent replacement.
		c.AgentKeys = append(c.AgentKeys, config.AgentKey{Name: n, Hash: k.Hash, Combos: k.Combos, NoTraining: k.NoTraining})
	}
	for i := range c.AgentKeys {
		if a, ok := o.Agents[c.AgentKeys[i].Name]; ok {
			k := &c.AgentKeys[i]
			k.Disabled, k.DailyBudgetUSD, k.RequestsPerMinute = a.Disabled, max(a.DailyBudgetUSD, 0), max(a.RequestsPerMinute, 0)
		}
	}
	names := make([]string, 0, len(o.Combos))
	for n := range o.Combos {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, name := range names {
		m := o.Combos[name]
		if m.Strategy == "" {
			m.Strategy = "fallback"
		}
		i := slices.IndexFunc(c.Combos, func(x config.Combo) bool { return x.Name == name })
		if i < 0 {
			c.Combos = append(c.Combos, config.Combo{Name: name})
			i = len(c.Combos) - 1
		}
		c.Combos[i].Strategy, c.Combos[i].Steps = m.Strategy, m.Steps
		if m.Compact != nil {
			c.Combos[i].Compact = *m.Compact
		}
	}
	return c.Validate()
}

// Change is what Orbit passes on.
type Change struct {
	ID    int64     `json:"id"`
	Text  string    `json:"text"`
	Proof Assertion `json:"proof"`
}

// Result codes go back to Orbit, which has the words for them.
const (
	Applied   = ""
	BadProof  = "proof"
	Expired   = "expired"
	Invalid   = "invalid"
	NotStored = "not_stored"
)

const maxAge = time.Hour

// Accept checks a change and keeps it. It returns one of the result codes, and the config to
// use when it was applied.
func Accept(file string, getenv func(string) string, ch Change, now time.Time) (string, *config.Config) {
	c, err := config.Load(file, getenv)
	if err != nil {
		return Invalid, nil
	}
	f := At(c.Database)
	owner, err := ReadOwner(f.Owner)
	if err != nil || owner.verify(Challenge(owner.ID, ch.Text), ch.Proof) != nil {
		return BadProof, nil
	}
	var o Overrides
	d := json.NewDecoder(strings.NewReader(ch.Text))
	d.DisallowUnknownFields()
	if d.Decode(&o) != nil {
		return Invalid, nil
	}
	old, err := f.Read()
	if err != nil {
		return NotStored, nil
	}
	if o.At <= old.At || now.Sub(time.Unix(o.At, 0)) > maxAge || time.Unix(o.At, 0).Sub(now) > 5*time.Minute {
		return Expired, nil
	}
	if Apply(c, o) != nil {
		return Invalid, nil
	}
	tmp := f.Overrides + ".tmp"
	if os.WriteFile(tmp, []byte(ch.Text), 0o600) != nil || os.Rename(tmp, f.Overrides) != nil {
		return NotStored, nil
	}
	return Applied, c
}
