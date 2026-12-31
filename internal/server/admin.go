package server

// What the owner can do on the machine itself: watch requests go by and try a model.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/router"
)

// publish tells the watchers about a finished request: who, where, how long and how much.
// Never a prompt or an answer. A watcher that does not keep up misses lines.
func (s *Server) publish(e ledger.Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.watchers) == 0 {
		return
	}
	b, _ := json.Marshal(map[string]any{"at": e.At.UTC().Format(time.RFC3339), "agent_key": e.AgentKey, "combo": e.Combo,
		"provider": e.Provider, "key": e.KeyLabel, "model": e.Model, "status": e.Status, "ttfb_ms": e.TTFBms, "total_ms": e.TotalMs,
		"attempts": e.Attempts, "tokens_in": e.In, "tokens_out": e.Out, "cost_usd": e.CostUSD})
	for ch := range s.watchers {
		select {
		case ch <- b:
		default:
		}
	}
}

// tail streams the requests as they finish.
func (s *Server) tail(w http.ResponseWriter, r *http.Request) {
	ch := make(chan []byte, 64)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.watchers, ch)
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flush := http.NewResponseController(w)
	_ = flush.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			_ = flush.Flush()
		}
	}
}

// test sends a tiny request to every candidate of a model and says what each one did. It costs
// a few tokens and touches no cooldown.
func (s *Server) test(w http.ResponseWriter, r *http.Request) {
	// A page in a browser on this machine could send this form; it can not set this header.
	if r.Header.Get("X-Orbit-Gateway") != "1" {
		writeJSON(w, 403, map[string]string{"error": "missing header"})
		return
	}
	c := s.Config()
	combo, err := router.Resolve(c, r.URL.Query().Get("model"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	all := *combo
	all.Strategy = "fallback"
	plan, skipped := s.State.Plan(c, &all, config.Chat, nil, "test")
	type result struct {
		Provider string `json:"provider"`
		Key      string `json:"key"`
		Model    string `json:"model"`
		Status   int    `json:"status"`
		Ms       int64  `json:"ms"`
	}
	out := []result{}
	body := []byte(`{"model":"x","max_tokens":16,"messages":[{"role":"user","content":"Reply with OK"}]}`)
	for _, cand := range plan {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		start := time.Now()
		status := 200
		a, fail := s.try(r.WithContext(ctx), c, cand, config.Chat, body, false, "test")
		if fail != nil {
			status = fail.status
		} else {
			a.close()
		}
		cancel()
		out = append(out, result{cand.Provider.Name, cand.Key.Label, cand.Model, status, time.Since(start).Milliseconds()})
	}
	writeJSON(w, 200, map[string]any{"results": out, "skipped": skipped})
}
