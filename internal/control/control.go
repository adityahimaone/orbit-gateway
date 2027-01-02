package control

import (
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func hexOf(b []byte) string { return hex.EncodeToString(b) }

// Overrides is all that Orbit may change. The addresses and keys of the providers in the config
// file, and the settings of its agent keys that decide who may use a provider that trains, stay in
// that file, which only this machine can write. Orbit may add providers and keys of its own.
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
	// Hint is the last four characters of the key and CreatedAt when it was made, so that the
	// owner can tell keys apart. Neither decides anything.
	Hint      string `json:"hint,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

// Provider switches a provider of the config file, or adds keys to it. With endpoints it is a
// provider made on the Gateway page, which may not share a name with one in the file.
type Provider struct {
	Disabled bool     `json:"disabled"`
	Keys     []Sealed `json:"keys,omitempty"`

	Endpoints     map[config.Format]string `json:"endpoints,omitempty"`
	Auth          string                   `json:"auth,omitempty"`
	SessionHeader string                   `json:"session_header,omitempty"`
	Models        []config.Model           `json:"models,omitempty"`
	MayTrain      *bool                    `json:"may_train,omitempty"`
	Balance       string                   `json:"balance,omitempty"`
}

// Sealed is a provider key encrypted for this machine.
type Sealed struct {
	Label  string `json:"label"`
	Sealed string `json:"sealed"`
	Weight int    `json:"weight,omitempty"`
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

// Files are where the owner, the applied settings and the private key for sealed provider keys
// are kept: next to the database.
type Files struct{ Owner, Overrides, Seal string }

// At returns the files for a database path.
func At(database string) Files {
	dir := filepath.Dir(database)
	return Files{filepath.Join(dir, "owner.json"), filepath.Join(dir, "control.json"), filepath.Join(dir, "seal.key")}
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
	if err := applyProviders(c, o); err != nil {
		return err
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
		// A hint is never more than the end of a key, whoever sent it.
		if len(k.Hint) > 4 {
			return errors.New("agent key " + n + ": hint too long")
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

func applyProviders(c *config.Config, o Overrides) error {
	var private *ecdh.PrivateKey
	keys := func(p *config.Provider, sealed []Sealed) error {
		for _, k := range sealed {
			if private == nil {
				var err error
				if private, err = At(c.Database).private(); err != nil {
					return fmt.Errorf("sealed keys: %w", err)
				}
			}
			secret, err := open(private, k.Sealed, sealContext(p.Name, p.Endpoints))
			if err != nil {
				return fmt.Errorf("provider %q key %q %w", p.Name, k.Label, err)
			}
			p.Keys = append(p.Keys, config.Key{Label: k.Label, Weight: max(k.Weight, 1), Secret: secret, Web: true})
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(o.Providers)) {
		p := o.Providers[name]
		i := slices.IndexFunc(c.Providers, func(x config.Provider) bool { return x.Name == name })
		if len(p.Endpoints) == 0 {
			// A switch or extra keys for a provider of the file. One the file lost is ignored.
			if i < 0 {
				continue
			}
			c.Providers[i].Disabled = p.Disabled
			// Prices and limits for its models. The one from Orbit wins over the file.
			for _, m := range p.Models {
				if had := c.Providers[i].Model(m.Name); had != nil {
					*had = m
				} else {
					c.Providers[i].Models = append(c.Providers[i].Models, m)
				}
			}
			if err := keys(&c.Providers[i], p.Keys); err != nil {
				return err
			}
			continue
		}
		// Replacing a provider of the file would send its keys to another address.
		if i >= 0 {
			return fmt.Errorf("provider %q is in the config file", name)
		}
		for _, raw := range p.Endpoints {
			if !strings.HasPrefix(raw, "https://") {
				return fmt.Errorf("provider %q: the address must use https", name)
			}
		}
		added := config.Provider{Name: name, Web: true, Disabled: p.Disabled, Endpoints: p.Endpoints, Auth: p.Auth,
			SessionHeader: p.SessionHeader, Models: p.Models, MayTrain: p.MayTrain, Balance: p.Balance}
		if err := keys(&added, p.Keys); err != nil {
			return err
		}
		c.Providers = append(c.Providers, added)
	}
	return nil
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
	return keep(c, f, ch.Text, now)
}

// Local takes a change from the gateway's own page. Whoever calls it has already checked that the
// owner sent it: there is no passkey for an address on this machine.
func Local(file string, getenv func(string) string, text string, now time.Time) (string, *config.Config) {
	c, err := config.Load(file, getenv)
	if err != nil {
		return Invalid, nil
	}
	return keep(c, At(c.Database), text, now)
}

// keep checks the settings of a change and writes them down.
func keep(c *config.Config, f Files, text string, now time.Time) (string, *config.Config) {
	var o Overrides
	d := json.NewDecoder(strings.NewReader(text))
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
	if os.WriteFile(tmp, []byte(text), 0o600) != nil || os.Rename(tmp, f.Overrides) != nil {
		return NotStored, nil
	}
	return Applied, c
}
