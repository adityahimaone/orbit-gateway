package router

import (
	"testing"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func TestLongRequestsGoToAStepThatFits(t *testing.T) {
	s := NewState()
	c, m := cfg("fallback")
	c.Providers[0].Models[0].Context = 1000
	order := func(size int) string {
		plan, _ := s.Plan(c, m, config.Chat, nil, "a", Request{Size: size})
		if len(plan) != 3 {
			t.Fatalf("no step may be lost: %+v", plan)
		}
		return plan[0].Provider.Name
	}
	if order(900) != "dear" || order(1100) != "cheap" {
		t.Fatal("the step that is too small goes last, and only then")
	}
	// Both too small: the larger one first.
	c.Providers[1].Models[0].Context = 500
	if order(1100) != "dear" {
		t.Fatal("the largest goes first when none fits")
	}
	// A refusal is remembered without any length in the config, until a longer one works.
	c, m = cfg("fallback")
	plan, _ := s.Plan(c, m, config.Chat, nil, "a", Request{Size: 5000})
	s.Short(plan[0])
	if order(6000) != "cheap" || order(4000) != "dear" {
		t.Fatal("a refusal for length teaches the limit")
	}
	s.Worked(plan[0], time.Millisecond)
	if order(6000) != "dear" {
		t.Fatal("a request that works corrects the limit")
	}
}

func TestTroubleLastsUntilTheKeyWorks(t *testing.T) {
	s := NewState()
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	c, _ := cfg("fallback")
	dear := Candidate{Provider: &c.Providers[0], Key: &c.Providers[0].Keys[0], Model: "m"}
	keys := func() int { k, _ := s.Needs(); return len(k) }
	s.Failed(dear, 429, 0)
	if keys() != 0 {
		t.Fatal("a rate limit clears by itself")
	}
	s.Failed(dear, 401, 0)
	select {
	case <-s.Changed:
	default:
		t.Fatal("a rejected key is told at once")
	}
	now = now.Add(2 * time.Hour)
	if keys() != 1 {
		t.Fatal("it outlasts the cooldown")
	}
	s.Worked(dear, time.Millisecond)
	if keys() != 0 {
		t.Fatal("it ends when the key works")
	}
	s.Failed(dear, 402, 0)
	s.Accepted("dear", "1", false)
	if keys() != 1 {
		t.Fatal("a list of models does not prove credit")
	}
	s.Accepted("dear", "1", true)
	if keys() != 0 {
		t.Fatal("an answer does")
	}
	// A new secret under the same label starts clean, and the key is used again at once.
	c.Providers[0].Keys[0].Secret = "old"
	s.Failed(dear, 401, 0)
	next, _ := cfg("fallback")
	next.Providers[0].Keys[0].Secret = "new"
	s.Moved(c, next)
	if keys() != 0 || len(s.Health()) != 0 {
		t.Fatal("a replaced key keeps no trouble")
	}
}

func TestComboIsDownAfterAMinute(t *testing.T) {
	s := NewState()
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	down := func() int { _, d := s.Needs(); return len(d) }
	s.Ended("main", false)
	now = now.Add(10 * time.Second)
	s.Ended("main", false)
	if down() != 0 {
		t.Fatal("a short burst is not an outage")
	}
	now = now.Add(time.Minute)
	s.Ended("main", false)
	if down() != 1 {
		t.Fatal("it is down")
	}
	s.Ended("main", true)
	if down() != 0 {
		t.Fatal("it is back")
	}
	s.Ended("main", false)
	now = now.Add(time.Minute)
	s.Ended("main", false)
	now = now.Add(25 * time.Hour)
	if down() != 0 {
		t.Fatal("nobody asked for a day")
	}
}
