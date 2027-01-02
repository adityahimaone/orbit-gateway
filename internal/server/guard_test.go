package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func TestKeyRunsOnlySoMuchAtOnce(t *testing.T) {
	arrived, release := make(chan struct{}, 4), make(chan struct{})
	slow := upstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		arrived <- struct{}{}
		<-release
		chatOK(w, r, body)
	})
	h, _ := gateway(t, slow, slow, func(c *config.Config) { c.Limits.Concurrent = 2 })
	done := make(chan int, 2)
	for range 2 {
		go func() { code, _ := call(t, h, "/v1/chat/completions", hi); done <- code }()
		<-arrived
	}
	if code, body := call(t, h, "/v1/chat/completions", hi); code != 429 || !strings.Contains(body, "at once") {
		t.Fatal(code, body)
	}
	close(release)
	if a, b := <-done, <-done; a != 200 || b != 200 {
		t.Fatal(a, b)
	}
	if code, _ := call(t, h, "/v1/chat/completions", hi); code != 200 {
		t.Fatal("a finished request gives its place back", code)
	}
}

func TestDefaultLimitHoldsForAKeyWithoutOne(t *testing.T) {
	u := upstream(t, chatOK)
	h, _ := gateway(t, u, u, func(c *config.Config) { c.Limits.RequestsPerMinute = 2 })
	for i, want := range []int{200, 200, 429} {
		if code, _ := call(t, h, "/v1/chat/completions", hi); code != want {
			t.Fatal(i, code)
		}
	}
	h, _ = gateway(t, u, u, func(c *config.Config) { c.Limits.RequestsPerMinute = 1; c.AgentKeys[0].RequestsPerMinute = 3 })
	for range 3 {
		if code, _ := call(t, h, "/v1/chat/completions", hi); code != 200 {
			t.Fatal("its own limit wins", code)
		}
	}
}

func TestPlacesAndRefusals(t *testing.T) {
	u := upstream(t, chatOK)
	h, s := gateway(t, u, u, nil)
	from := func(country, key string) int {
		req, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("CF-IPCountry", country)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	told := func() bool {
		select {
		case <-s.State.Changed:
			return true
		default:
			return false
		}
	}
	a := &s.Config().AgentKeys[0]
	from("ID", testKey)
	from("XX", testKey)
	from("<b>", testKey)
	if told() {
		t.Fatal("the first country is no news")
	}
	from("SG", testKey)
	from("SG", testKey)
	if got := s.Places(a); !told() || len(got) != 2 || got[1].Country != "SG" {
		t.Fatalf("%+v", got)
	}
	// It outlives a restart.
	if again := New(s.Config(), s.Ledger, s.Log); len(again.Places(a)) != 2 {
		t.Fatal("forgotten")
	}
	for i := range many {
		if code := from("RU", fmt.Sprint("ogw_guess", i)); code != 401 {
			t.Fatal(code)
		}
	}
	if s.Refused().Count != many || !told() || len(s.Places(a)) != 2 {
		t.Fatal(s.Refused(), s.Places(a))
	}
}
