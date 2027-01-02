// Package router decides which provider, key and model serve a request, and remembers what failed.
package router

import (
	"errors"
	"hash/fnv"
	"math/rand/v2"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// Candidate is one way to serve a request.
type Candidate struct {
	Provider *config.Provider
	Key      *config.Key
	Model    string
	// Upstream is the format to speak to the provider. It equals the client format when possible.
	Upstream config.Format
	// Size is about how many tokens the request holds. TooLong says that it is more than the
	// model is known to take, so this is only tried when nothing else is left.
	Size    int
	TooLong bool
}

// Request is what is known about a request before it is sent.
type Request struct {
	// Light asks the "smart" strategy for the cheapest step.
	Light bool
	// Size is about how many tokens it holds, 0 when unknown.
	Size int
}

// State remembers cooldowns and latency. It is safe for concurrent use.
type State struct {
	mu      sync.Mutex
	cool    map[string]cooldown
	latency map[string]time.Duration // smoothed time to first byte per provider and model
	turn    map[string]uint64
	// short holds the smallest request that a provider and model refused for its length.
	short   map[string]int
	trouble map[string]Trouble
	down    map[string]outage
	now     func() time.Time

	// Changed gets a word when there is something the owner should hear of soon.
	Changed chan struct{}
}

type cooldown struct {
	until  time.Time
	fails  int
	reason string
}

// NewState makes an empty state.
func NewState() *State {
	return &State{cool: map[string]cooldown{}, latency: map[string]time.Duration{}, turn: map[string]uint64{}, short: map[string]int{},
		trouble: map[string]Trouble{}, down: map[string]outage{}, now: time.Now, Changed: make(chan struct{}, 1)}
}

// ErrUnknownModel means no combo or provider answers to the name.
var ErrUnknownModel = errors.New("unknown model: use a combo name, a matched name or provider/model")

// Resolve finds the combo for a client model name. A "provider/model" name is a one step combo.
func Resolve(c *config.Config, model string) (*config.Combo, error) {
	for i := range c.Combos {
		if c.Combos[i].Name == model {
			return &c.Combos[i], nil
		}
	}
	if p, m, ok := strings.Cut(model, "/"); ok && m != "" && c.Provider(p) != nil {
		return &config.Combo{Name: model, Strategy: "fallback", Steps: []config.Step{{Provider: p, Model: m}}}, nil
	}
	for i := range c.Combos {
		for _, pat := range c.Combos[i].Match {
			if ok, _ := path.Match(pat, model); ok {
				return &c.Combos[i], nil
			}
		}
	}
	return nil, ErrUnknownModel
}

// Allowed says whether the agent key may use the combo. A direct provider/model name is only
// open to keys without a combo list.
func Allowed(a *config.AgentKey, combo *config.Combo) bool {
	return len(a.Combos) == 0 || slices.Contains(a.Combos, combo.Name)
}

// Skipped explains why a step is not tried.
type Skipped struct {
	Provider, Key, Model, Reason string
}

// Plan lists the candidates in the order they will be tried. session keeps "sticky" combos on one key.
func (s *State) Plan(c *config.Config, combo *config.Combo, client config.Format, a *config.AgentKey, session string, about ...Request) (out []Candidate, skipped []Skipped) {
	var resting []Candidate
	var ask Request
	if len(about) > 0 {
		ask = about[0]
	}
	steps := slices.Clone(combo.Steps)
	switch combo.Strategy {
	case "round_robin":
		steps = rotate(steps, s.next(combo.Name))
	case "sticky":
		steps = rotate(steps, hash(session))
	case "cheapest":
		sort.SliceStable(steps, func(i, j int) bool { return price(c, steps[i]) < price(c, steps[j]) })
	case "smart":
		// A small request without tools goes to the cheapest step, the rest follows the list.
		if ask.Light {
			sort.SliceStable(steps, func(i, j int) bool { return price(c, steps[i]) < price(c, steps[j]) })
		}
	case "fastest":
		s.mu.Lock()
		sort.SliceStable(steps, func(i, j int) bool {
			return s.latency[steps[i].Provider+"/"+steps[i].Model] < s.latency[steps[j].Provider+"/"+steps[j].Model]
		})
		s.mu.Unlock()
	}
	for _, step := range steps {
		p := c.Provider(step.Provider)
		switch {
		case p == nil || p.Disabled:
			skipped = append(skipped, Skipped{Provider: step.Provider, Model: step.Model, Reason: "provider disabled"})
			continue
		case a != nil && a.NoTraining && p.Trains():
			skipped = append(skipped, Skipped{Provider: p.Name, Model: step.Model, Reason: "may train on prompts"})
			continue
		}
		upstream, ok := pick(p, client)
		if !ok {
			skipped = append(skipped, Skipped{Provider: p.Name, Model: step.Model, Reason: "speaks only responses"})
			continue
		}
		for _, k := range s.order(p, combo, session) {
			if reason, cooling := s.cooling(p.Name, k.Label, step.Model); cooling {
				// A passing server error is worth another try when there is nothing else.
				if reason == "provider error" {
					resting = append(resting, Candidate{Provider: p, Key: k, Model: step.Model, Upstream: upstream})
				}
				skipped = append(skipped, Skipped{p.Name, k.Label, step.Model, "cooling down: " + reason})
				continue
			}
			out = append(out, Candidate{Provider: p, Key: k, Model: step.Model, Upstream: upstream})
		}
	}
	if len(out) == 0 {
		out = resting
	}
	return s.fitting(out, ask.Size), skipped
}

// fitting puts the models that are too small for the request last, the largest of them first. The
// size is an estimate, so none is left out.
func (s *State) fitting(in []Candidate, size int) []Candidate {
	if size <= 0 {
		return in
	}
	limits := map[string]int{}
	s.mu.Lock()
	for i := range in {
		c := &in[i]
		name := c.Provider.Name + "/" + c.Model
		limit := 0
		if m := c.Provider.Model(c.Model); m != nil {
			limit = m.Context
		}
		if short := s.short[name]; short > 0 && (limit == 0 || short <= limit) {
			limit = short - 1
		}
		limits[name] = limit
		c.Size, c.TooLong = size, limit > 0 && size > limit
	}
	s.mu.Unlock()
	sort.SliceStable(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.TooLong != b.TooLong {
			return b.TooLong
		}
		return a.TooLong && limits[a.Provider.Name+"/"+a.Model] > limits[b.Provider.Name+"/"+b.Model]
	})
	return in
}

// Short remembers that a model refused a request for its length. Its key did nothing wrong.
func (s *State) Short(c Candidate) {
	if c.Size <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := c.Provider.Name + "/" + c.Model
	if had := s.short[name]; had == 0 || c.Size < had {
		s.short[name] = c.Size
	}
}

// pick prefers the client's own format, so nothing has to be translated. Translating into the
// responses format is not supported, so such a provider only serves responses clients.
func pick(p *config.Provider, client config.Format) (config.Format, bool) {
	if _, ok := p.Endpoints[client]; ok {
		return client, true
	}
	for _, f := range []config.Format{config.Chat, config.Messages} {
		if _, ok := p.Endpoints[f]; ok {
			return f, true
		}
	}
	return "", false
}

// order spreads requests over a provider's keys by weight, keeping one session on one key so
// that the provider's prompt cache keeps working.
func (s *State) order(p *config.Provider, combo *config.Combo, session string) []*config.Key {
	keys := make([]*config.Key, len(p.Keys))
	total := 0
	for i := range p.Keys {
		keys[i] = &p.Keys[i]
		total += p.Keys[i].Weight
	}
	if len(keys) < 2 {
		return keys
	}
	var n int
	if combo.Strategy == "round_robin" || session == "" {
		n = rand.IntN(total)
	} else {
		n = int(hash(p.Name+"\x00"+session) % uint64(total))
	}
	for i, k := range keys {
		if n < k.Weight {
			return rotate(keys, uint64(i))
		}
		n -= k.Weight
	}
	return keys
}

func rotate[T any](in []T, by uint64) []T {
	if len(in) == 0 {
		return in
	}
	i := int(by % uint64(len(in)))
	return append(slices.Clone(in[i:]), in[:i]...)
}

func hash(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

func price(c *config.Config, s config.Step) float64 {
	if p := c.Provider(s.Provider); p != nil {
		if m := p.Model(s.Model); m != nil && m.PriceIn != nil && m.PriceOut != nil {
			return *m.PriceIn + *m.PriceOut
		}
	}
	return 1e18 // unpriced goes last
}

func (s *State) next(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.turn[name]
	s.turn[name] = n + 1
	return n
}

func (s *State) cooling(provider, key, model string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range []string{provider + "\x00" + key, provider + "\x00" + key + "\x00" + model} {
		if c := s.cool[id]; s.now().Before(c.until) {
			return c.reason, true
		}
	}
	return "", false
}

// Failed puts a key to rest. A rejected key or empty balance rests the whole key, anything
// else only that key for that model. retryAfter from the provider wins over our own backoff.
func (s *State) Failed(c Candidate, status int, retryAfter time.Duration) {
	id := c.Provider.Name + "\x00" + c.Key.Label
	var base time.Duration
	reason := "error"
	switch status {
	case 401, 403:
		base, reason = 10*time.Minute, "key rejected"
	case 402:
		base, reason = 30*time.Minute, "out of credit"
	case 404:
		id, base, reason = id+"\x00"+c.Model, 10*time.Minute, "model not found"
	case 429:
		id, base, reason = id+"\x00"+c.Model, 5*time.Second, "rate limited"
	default:
		id, base, reason = id+"\x00"+c.Model, 2*time.Second, "provider error"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cd := s.cool[id]
	if s.now().Sub(cd.until) > 10*time.Minute {
		cd.fails = 0
	}
	wait := min(base<<min(cd.fails, 6), 30*time.Minute)
	if retryAfter > 0 {
		wait = min(retryAfter, 24*time.Hour)
	}
	s.cool[id] = cooldown{until: s.now().Add(wait), fails: cd.fails + 1, reason: reason}
	if reason == "key rejected" || reason == "out of credit" {
		s.mark(c.Provider.Name, c.Key.Label, reason)
	}
}

// Worked clears the failures of a candidate and records its time to first byte.
func (s *State) Worked(c Candidate, ttfb time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := c.Provider.Name + "\x00" + c.Key.Label
	delete(s.cool, id)
	delete(s.cool, id+"\x00"+c.Model)
	if _, ok := s.trouble[id]; ok {
		delete(s.trouble, id)
		s.tell()
	}
	lk := c.Provider.Name + "/" + c.Model
	if short := s.short[lk]; short > 0 && c.Size >= short {
		delete(s.short, lk)
	}
	if old, ok := s.latency[lk]; ok {
		ttfb = (old*7 + ttfb*3) / 10
	}
	s.latency[lk] = ttfb
}

// Cooling lists what is resting now.
type Cooling struct {
	Provider string    `json:"provider"`
	Key      string    `json:"key"`
	Model    string    `json:"model,omitempty"`
	Reason   string    `json:"reason"`
	Until    time.Time `json:"until"`
}

// Health returns the active cooldowns.
func (s *State) Health() []Cooling {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Cooling{}
	for id, c := range s.cool {
		if !s.now().Before(c.until) {
			continue
		}
		parts := strings.SplitN(id, "\x00", 3)
		h := Cooling{Provider: parts[0], Key: parts[1], Reason: c.reason, Until: c.until.UTC()}
		if len(parts) == 3 {
			h.Model = parts[2]
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider+out[i].Key < out[j].Provider+out[j].Key })
	return out
}
