package router

// What the owner has to hear of: keys that will not work again by themselves, and combos that
// answer nobody. A cooldown ends by its own clock. These last until something works.

import (
	"sort"
	"strings"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// Trouble is a key that needs the owner.
type Trouble struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Reason   string `json:"reason"`
	Since    int64  `json:"since"`
}

// Down is a combo of which every step failed for more than a moment.
type Down struct {
	Combo string `json:"combo"`
	Since int64  `json:"since"`
}

type outage struct {
	since, last time.Time
}

const (
	// A burst of refusals that is over within a minute is not worth a message.
	moment = time.Minute
	// A combo that nobody asked for in a day is not known to be down.
	forgotten = 24 * time.Hour
)

// tell never waits. The lock is held.
func (s *State) tell() {
	select {
	case s.Changed <- struct{}{}:
	default:
	}
}

// Tell asks for a report soon.
func (s *State) Tell() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell()
}

// mark notes a key in trouble. The lock is held.
func (s *State) mark(provider, key, reason string) {
	id := provider + "\x00" + key
	if s.trouble[id].Reason == reason {
		return
	}
	s.trouble[id] = Trouble{provider, key, reason, s.now().Unix()}
	s.tell()
}

// Refused notes what a check of the key found, and rests it like a failed request would.
func (s *State) Refused(p *config.Provider, k *config.Key, status int) {
	s.Failed(Candidate{Provider: p, Key: k}, status, 0)
}

// Accepted ends the trouble and the rest of a key that a check found working. A list of models
// says nothing about credit, so only a real answer ends "out of credit".
func (s *State) Accepted(provider, key string, credit bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := provider + "\x00" + key
	if c, ok := s.cool[id]; ok && (credit || c.reason == "key rejected") {
		delete(s.cool, id)
	}
	if t, ok := s.trouble[id]; ok && (credit || t.Reason == "key rejected") {
		delete(s.trouble, id)
		s.tell()
	}
}

// Broke says whether the key ran out of credit and has not worked since.
func (s *State) Broke(provider, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trouble[provider+"\x00"+key].Reason == "out of credit"
}

// Ended notes how a request to a combo ended.
func (s *State) Ended(combo string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	o, had := s.down[combo]
	shown := had && o.last.Sub(o.since) >= moment
	if ok {
		delete(s.down, combo)
		if shown {
			s.tell()
		}
		return
	}
	if !had || now.Sub(o.last) > forgotten {
		o = outage{since: now}
		shown = false
	}
	o.last = now
	s.down[combo] = o
	if !shown && o.last.Sub(o.since) >= moment {
		s.tell()
	}
}

// Needs lists the keys and combos that need the owner.
func (s *State) Needs() ([]Trouble, []Down) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, combos := []Trouble{}, []Down{}
	for _, t := range s.trouble {
		keys = append(keys, t)
	}
	for name, o := range s.down {
		if o.last.Sub(o.since) >= moment && s.now().Sub(o.last) <= forgotten {
			combos = append(combos, Down{name, o.since.Unix()})
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Provider+"\x00"+keys[i].Key < keys[j].Provider+"\x00"+keys[j].Key })
	sort.Slice(combos, func(i, j int) bool { return combos[i].Combo < combos[j].Combo })
	return keys, combos
}

// Moved forgets what was learned about keys that are gone or have a new secret, about providers
// that are switched off, and about combos that were changed.
func (s *State) Moved(old, next *config.Config) {
	same := func(provider, key string) bool {
		a, b := old.Provider(provider), next.Provider(provider)
		if a == nil || b == nil || b.Disabled {
			return false
		}
		find := func(p *config.Provider) string {
			for _, k := range p.Keys {
				if k.Label == key {
					return k.Secret
				}
			}
			return ""
		}
		return find(a) != "" && find(a) == find(b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.cool {
		if p := strings.SplitN(id, "\x00", 3); !same(p[0], p[1]) {
			delete(s.cool, id)
		}
	}
	for id, t := range s.trouble {
		if !same(t.Provider, t.Key) {
			delete(s.trouble, id)
		}
	}
	// Any change may be the repair of a combo that is down: the next request says so.
	clear(s.down)
}
