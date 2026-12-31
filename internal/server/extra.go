package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/router"
	"github.com/adityahimaone/orbit-gateway/internal/usage"
)

// plan resolves the body's model for a key, writing the error itself when it cannot.
func (s *Server) plan(w http.ResponseWriter, r *http.Request, a *config.AgentKey, f config.Format, body []byte) (*config.Combo, []router.Candidate, bool) {
	c := s.Config()
	combo, err := router.Resolve(c, gjson.GetBytes(body, "model").String())
	if err != nil {
		writeError(w, f, 404, "not_found_error", err.Error())
		return nil, nil, false
	}
	if !router.Allowed(a, combo) {
		writeError(w, f, 403, "permission_error", "this gateway key may not use that model")
		return nil, nil, false
	}
	plan, _ := s.State.Plan(c, combo, f, a, sessionID(r, a.Name, body))
	return combo, plan, true
}

// forward sends a request that is not streamed or translated to one URL.
func (s *Server) forward(r *http.Request, cand router.Candidate, url string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.Config().Timeouts.HeaderSeconds)*time.Second)
	defer cancel()
	req, err := s.upstreamRequest(ctx, r, cand, url, body, sessionID(r, "", body))
	if err != nil {
		return 0, nil, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	return res.StatusCode, redact(b, cand.Key.Secret), err
}

// countTokens asks a provider that speaks messages, and estimates otherwise.
func (s *Server) countTokens(w http.ResponseWriter, r *http.Request, a *config.AgentKey) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	_, plan, ok := s.plan(w, r, a, config.Messages, body)
	if !ok {
		return
	}
	for _, cand := range plan {
		if cand.Upstream != config.Messages {
			continue
		}
		sent, _ := sjson.SetBytes(body, "model", cand.Model)
		url := strings.TrimRight(cand.Provider.Endpoints[config.Messages], "/") + "/v1/messages/count_tokens"
		status, b, err := s.forward(r, cand, url, sent)
		if err == nil && status == 200 && gjson.GetBytes(b, "input_tokens").Exists() {
			writeJSON(w, 200, map[string]any{"input_tokens": gjson.GetBytes(b, "input_tokens").Int()})
			return
		}
		break
	}
	// About four bytes a token. Good enough for a client deciding when to compact.
	w.Header().Set("x-orbit-estimate", "1")
	writeJSON(w, 200, map[string]any{"input_tokens": len(body) / 4})
}

// embeddings passes through to providers with an OpenAI compatible endpoint.
func (s *Server) embeddings(w http.ResponseWriter, r *http.Request, a *config.AgentKey) {
	start := time.Now()
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if a.DailyBudgetUSD > 0 {
		if spent, err := s.Ledger.Spent(r.Context(), a.Name); err != nil || spent >= a.DailyBudgetUSD {
			writeError(w, config.Chat, 429, "rate_limit_error", "this gateway key has no budget left for today (UTC)")
			return
		}
	}
	combo, plan, ok := s.plan(w, r, a, config.Chat, body)
	if !ok {
		return
	}
	attempts := 0
	for _, cand := range plan {
		if cand.Upstream != config.Chat {
			continue
		}
		attempts++
		sent, _ := sjson.SetBytes(body, "model", cand.Model)
		status, b, err := s.forward(r, cand, strings.TrimRight(cand.Provider.Endpoints[config.Chat], "/")+"/embeddings", sent)
		if err != nil || status >= 401 && status != 422 {
			if r.Context().Err() == nil {
				s.State.Failed(cand, status, 0)
			}
			continue
		}
		tokens := usage.Body(config.Chat, b)
		cost, priced := usage.Cost(cand.Provider.Model(cand.Model), tokens)
		s.record(ledger.Entry{At: start, AgentKey: a.Name, Combo: combo.Name, Provider: cand.Provider.Name, KeyLabel: cand.Key.Label,
			Model: cand.Model, Client: "embeddings", Upstream: "embeddings", In: tokens.In, CacheRead: tokens.CacheRead,
			CostUSD: cost, Priced: priced, Status: status, TotalMs: time.Since(start).Milliseconds(), Attempts: attempts})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
		return
	}
	writeError(w, config.Chat, 503, "api_error", "no provider could make the embeddings")
}
