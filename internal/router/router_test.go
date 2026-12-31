package router

import (
	"testing"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func cfg(strategy string) (*config.Config, *config.Combo) {
	cheap, dear := 0.1, 5.0
	c := &config.Config{
		Providers: []config.Provider{
			{Name: "dear", Endpoints: map[config.Format]string{config.Chat: "x"}, Keys: []config.Key{{Label: "1", Weight: 1}}, Models: []config.Model{{Name: "m", PriceIn: &dear, PriceOut: &dear}}},
			{Name: "cheap", Endpoints: map[config.Format]string{config.Messages: "x"}, Keys: []config.Key{{Label: "1", Weight: 1}, {Label: "2", Weight: 1}}, Models: []config.Model{{Name: "m", PriceIn: &cheap, PriceOut: &cheap}}},
		},
		Combos: []config.Combo{{Name: "c", Strategy: strategy, Steps: []config.Step{{Provider: "dear", Model: "m"}, {Provider: "cheap", Model: "m"}}}},
	}
	return c, &c.Combos[0]
}

func first(s *State, c *config.Config, m *config.Combo, session string) string {
	plan, _ := s.Plan(c, m, config.Chat, nil, session)
	return plan[0].Provider.Name + "/" + plan[0].Key.Label
}

func TestStrategies(t *testing.T) {
	s := NewState()
	c, m := cfg("cheapest")
	plan, _ := s.Plan(c, m, config.Chat, nil, "a")
	if plan[0].Provider.Name != "cheap" || plan[0].Upstream != config.Messages || plan[2].Upstream != config.Chat {
		t.Fatalf("%+v", plan)
	}
	c, m = cfg("round_robin")
	if a, b := first(s, c, m, ""), first(s, c, m, ""); a[:4] == b[:4] {
		t.Error("round robin did not move", a, b)
	}
	c, m = cfg("sticky")
	want := first(s, c, m, "session-1")
	for range 20 {
		if got := first(s, c, m, "session-1"); got != want {
			t.Fatal("a session moved", got, want)
		}
	}
	c, m = cfg("fastest")
	plan, _ = s.Plan(c, m, config.Chat, nil, "a")
	s.Worked(plan[0], 2*time.Second)
	s.Worked(plan[1], 10*time.Millisecond)
	if got := first(s, c, m, "a"); got[:5] != "cheap" {
		t.Error(got)
	}
}

func TestCooldownGrowsAndEnds(t *testing.T) {
	s := NewState()
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	c, m := cfg("fallback")
	plan, _ := s.Plan(c, m, config.Chat, nil, "a")
	s.Failed(plan[0], 429, 0)
	if first(s, c, m, "a")[:5] != "cheap" {
		t.Fatal("not resting")
	}
	now = now.Add(6 * time.Second)
	if first(s, c, m, "a")[:4] != "dear" {
		t.Fatal("still resting")
	}
	s.Failed(plan[0], 429, 0)
	now = now.Add(6 * time.Second)
	if first(s, c, m, "a")[:4] == "dear" {
		t.Fatal("the second failure must rest longer")
	}
	s.Failed(plan[0], 429, time.Hour)
	now = now.Add(59 * time.Minute)
	if len(s.Health()) != 1 {
		t.Fatal("Retry-After ignored")
	}
}

func TestResolve(t *testing.T) {
	c, _ := cfg("fallback")
	c.Combos[0].Match = []string{"claude-*"}
	for name, want := range map[string]string{"c": "c", "claude-opus": "c", "cheap/x/y": "cheap/x/y"} {
		if got, err := Resolve(c, name); err != nil || got.Name != want {
			t.Error(name, got, err)
		}
	}
	if _, err := Resolve(c, "other"); err == nil {
		t.Error("unknown model resolved")
	}
}
