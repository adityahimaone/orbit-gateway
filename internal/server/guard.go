package server

// What protects a gateway that anyone can reach. A key can not be guessed (256 random bits), so
// this is about one that leaked: it can only run so much at once, and the owner hears when it
// turns up in a new country or when refused keys keep coming.

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
)

// Refused is how many requests came without a good key in the last hour.
type Refused struct {
	Count int   `json:"count"`
	Since int64 `json:"since"`
}

// refusals counts per minute for an hour. An attacker can not make it grow.
type refusals struct {
	at    [60]int64
	count [60]int
	told  time.Time
}

// many is how many refusals in an hour are worth a report: more than a tool with an old key
// makes before its owner notices.
const many = 30

func (s *Server) refuse() {
	now := time.Now()
	s.mu.Lock()
	m := now.Unix() / 60
	i := m % 60
	if s.refused.at[i] != m {
		s.refused.at[i], s.refused.count[i] = m, 0
	}
	s.refused.count[i]++
	tell := s.refused.sum(now).Count >= many && now.Sub(s.refused.told) > time.Hour
	if tell {
		s.refused.told = now
	}
	s.mu.Unlock()
	if tell {
		s.State.Tell()
	}
}

func (f *refusals) sum(now time.Time) (out Refused) {
	m := now.Unix() / 60
	for i, at := range f.at {
		if f.count[i] > 0 && m-at < 60 {
			out.Count += f.count[i]
			if out.Since == 0 || at*60 < out.Since {
				out.Since = at * 60
			}
		}
	}
	return out
}

// Refused returns the count of the last hour.
func (s *Server) Refused() Refused {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused.sum(time.Now())
}

func (s *Server) enter(key string, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && s.running[key] >= limit {
		return false
	}
	s.running[key]++
	return true
}

func (s *Server) leave(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[key]--; s.running[key] <= 0 {
		delete(s.running, key)
	}
}

// keyID tells a key from a newer one of the same name.
func keyID(a *config.AgentKey) string { return a.Name + " " + a.Hash[:min(12, len(a.Hash))] }

// T1 is Tor, as Cloudflare writes it.
var country = regexp.MustCompile(`^[A-Z][A-Z0-9]$`)

// seen notes the country of a request, as Cloudflare tells it. The header only counts when it
// comes through the tunnel on this machine: anyone else could write what they like.
func (s *Server) seen(r *http.Request, a *config.AgentKey) {
	where := r.Header.Get("CF-IPCountry")
	if where == "XX" || !country.MatchString(where) {
		return
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return
	}
	id := keyID(a)
	s.mu.Lock()
	known := slices.ContainsFunc(s.places[id], func(p ledger.Place) bool { return p.Country == where })
	p := ledger.Place{Country: where, Since: time.Now().Unix()}
	if !known {
		s.places[id] = append(s.places[id], p)
	}
	first := len(s.places[id]) == 1
	s.mu.Unlock()
	if known {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Ledger.AddPlace(ctx, id, p); err != nil {
		s.Log.Error("ledger write failed", "error", err.Error())
	}
	if !first {
		s.State.Tell()
	}
}

// Places returns the countries an agent key was used from, the first one first.
func (s *Server) Places(a *config.AgentKey) []ledger.Place {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.places[keyID(a)])
}
