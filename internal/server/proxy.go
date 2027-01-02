package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/adityahimaone/orbit-gateway/internal/compact"
	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/router"
	"github.com/adityahimaone/orbit-gateway/internal/translate"
	"github.com/adityahimaone/orbit-gateway/internal/usage"
)

// attempt is one call to one provider that answered well enough to be passed on.
type attempt struct {
	res    *http.Response
	lines  *bufio.Reader
	held   [][]byte // lines read while deciding whether the stream is healthy
	body   []byte   // the whole answer when not streaming
	sent   []byte
	idle   *time.Timer
	cancel context.CancelFunc
}

func (a *attempt) close() {
	if a.idle != nil {
		a.idle.Stop()
	}
	if a.res != nil {
		a.res.Body.Close()
	}
	a.cancel()
}

// failure is why a candidate was not used.
type failure struct {
	status     int
	retryAfter time.Duration
	body       []byte
	// final means the request itself is at fault, so trying elsewhere would not help.
	final bool
	// long means the request does not fit this model. Another one may take it, and the key is fine.
	long bool
}

func (s *Server) proxy(client config.Format) func(http.ResponseWriter, *http.Request, *config.AgentKey) {
	return func(w http.ResponseWriter, r *http.Request, agent *config.AgentKey) {
		start := time.Now()
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		c := s.Config()
		model := gjson.GetBytes(body, "model").String()
		combo, err := router.Resolve(c, model)
		if err != nil {
			writeError(w, client, 404, "not_found_error", err.Error())
			return
		}
		if !router.Allowed(agent, combo) {
			writeError(w, client, 403, "permission_error", "this gateway key may not use that model")
			return
		}
		if agent.DailyBudgetUSD > 0 {
			spent, err := s.Ledger.Spent(r.Context(), agent.Name)
			if err != nil {
				writeError(w, client, 503, "api_error", "the budget cannot be checked")
				return
			}
			if spent >= agent.DailyBudgetUSD {
				if cheap := freeCombo(c, agent); cheap != nil {
					combo = cheap
				} else {
					writeError(w, client, 429, "rate_limit_error", "this gateway key has used its budget for today (UTC)")
					return
				}
			}
		}
		if combo.Compact {
			body = compact.ToolOutput(client, body)
		}
		stream := gjson.GetBytes(body, "stream").Bool()
		session := sessionID(r, agent.Name, body)
		if combo.Strategy == "fusion" {
			body = s.fuse(r, c, combo, client, agent, body, session)
			// The last step judges. The others are its fallback order when it fails.
			judge := *combo
			judge.Strategy, judge.Steps = "fallback", combo.Steps[len(combo.Steps)-1:]
			combo = &judge
		}
		plan, skipped := s.State.Plan(c, combo, client, agent, session, router.Request{Light: light(combo, body), Size: tokens(body)})

		entry := ledger.Entry{At: start, AgentKey: agent.Name, Combo: combo.Name, Client: string(client)}
		var last failure
		var long *failure
		tooShort := map[string]bool{}
		for _, cand := range plan {
			name := cand.Provider.Name + "/" + cand.Model
			if tooShort[name] {
				continue
			}
			entry.Attempts++
			entry.Provider, entry.KeyLabel, entry.Model, entry.Upstream = cand.Provider.Name, cand.Key.Label, cand.Model, string(cand.Upstream)
			tried := time.Now()
			a, fail := s.try(r, c, cand, client, body, stream, session)
			if fail != nil {
				if r.Context().Err() != nil {
					entry.Status, entry.TotalMs = 499, time.Since(start).Milliseconds()
					s.record(entry)
					return
				}
				last = *fail
				s.Log.Warn("provider failed", "provider", cand.Provider.Name, "key", cand.Key.Label, "model", cand.Model, "status", fail.status)
				if fail.long {
					s.State.Short(cand)
					tooShort[name], long = true, fail
					if cand.TooLong {
						// The rest take even less.
						break
					}
					continue
				}
				if fail.final {
					break
				}
				s.State.Failed(cand, fail.status, fail.retryAfter)
				continue
			}
			s.State.Worked(cand, time.Since(tried))
			entry.TTFBms = time.Since(start).Milliseconds()
			w.Header().Set("x-orbit-provider", cand.Provider.Name)
			w.Header().Set("x-orbit-model", cand.Model)
			tokens, status := s.deliver(w, r, a, cand, client, body, stream)
			a.close()
			if status == 502 {
				s.State.Failed(cand, status, 0)
			}
			cost, priced := usage.Cost(cand.Provider.Model(cand.Model), tokens)
			entry.In, entry.Out, entry.CacheRead, entry.CacheWrite = tokens.In, tokens.Out, tokens.CacheRead, tokens.CacheWrite
			entry.CostUSD, entry.Priced, entry.Status, entry.TotalMs = cost, priced, status, time.Since(start).Milliseconds()
			s.record(entry)
			s.ended(c, entry.Combo, status != 502)
			return
		}

		if long != nil && !last.final {
			// The client can make the request shorter, so it has to hear that first.
			entry.Status, entry.TotalMs = 400, time.Since(start).Milliseconds()
			s.record(entry)
			writeTooLong(w, client, gjson.GetBytes(long.body, "error.message").String())
			return
		}
		status, msg := last.status, "every provider of this model failed"
		if len(plan) == 0 {
			status, msg = 503, "no provider is available for this model: "+reasons(skipped)
		}
		if status < 400 {
			status = 502
		}
		entry.Status, entry.TotalMs = status, time.Since(start).Milliseconds()
		s.record(entry)
		if last.final {
			// The provider rejected the request itself. Pass its explanation on.
			if m := gjson.GetBytes(last.body, "error.message").String(); m != "" {
				msg = m
			}
			writeError(w, client, status, "invalid_request_error", msg)
			return
		}
		// Steps left out for this agent key alone say nothing about the combo.
		if len(plan) > 0 || strings.Contains(reasons(skipped), "cooling down") {
			s.ended(c, entry.Combo, false)
		}
		if status == 401 || status == 402 || status == 403 {
			// The provider's key is at fault, not the agent's: a 401 would make the tool drop its own key.
			status = 503
		}
		writeError(w, client, status, "api_error", msg)
	}
}

func reasons(sk []router.Skipped) string {
	var out []string
	for _, s := range sk {
		out = append(out, s.Provider+" "+s.Reason)
	}
	if out == nil {
		return "none configured"
	}
	return strings.Join(out, ", ")
}

// sessionID keeps one conversation on one key. Tools that send an id win, otherwise the
// first message identifies the conversation.
func sessionID(r *http.Request, agent string, body []byte) string {
	for _, h := range []string{"CommandCode-Session-Id", "X-Claude-Code-Session-Id", "Session_id", "Session-Id"} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}
	first := gjson.GetBytes(body, "messages.0").Raw
	if first == "" {
		first = gjson.GetBytes(body, "input.0").Raw
	}
	sum := sha256.Sum256([]byte(agent + "\x00" + first))
	return hex.EncodeToString(sum[:16])
}

var paths = map[config.Format]string{config.Chat: "/chat/completions", config.Messages: "/v1/messages", config.Responses: "/responses"}

func (s *Server) upstreamRequest(ctx context.Context, r *http.Request, cand router.Candidate, url string, body []byte, session string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	signIn(req, cand.Provider, cand.Upstream, cand.Key.Secret)
	if cand.Upstream == config.Messages {
		req.Header.Set("anthropic-version", "2023-06-01")
		if formatOf(r.URL.Path) == config.Messages {
			for _, h := range []string{"anthropic-version", "anthropic-beta"} {
				if v := r.Header.Get(h); v != "" {
					req.Header.Set(h, v)
				}
			}
		}
	}
	for k, v := range cand.Provider.Headers {
		req.Header.Set(k, v)
	}
	if h := cand.Provider.SessionHeader; h != "" {
		req.Header.Set(h, session)
	}
	return req, nil
}

// signIn adds the provider key the way the provider takes it.
func signIn(req *http.Request, p *config.Provider, f config.Format, secret string) {
	req.Header.Set("User-Agent", "orbit-gateway")
	auth := p.Auth
	if auth == "" {
		auth = "bearer"
		if f == config.Messages {
			auth = "x-api-key"
		}
	}
	if auth == "x-api-key" {
		req.Header.Set("x-api-key", secret)
	} else {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
}

// patch puts the provider's model name into a request, and asks a chat stream to report its
// usage. It copies the body once, and leaves the original for the next provider.
func patch(body []byte, model string, askUsage bool) []byte {
	old := gjson.GetBytes(body, "model")
	addUsage := askUsage && !gjson.GetBytes(body, "stream_options").Exists()
	end := bytes.LastIndexByte(body, '}')
	if old.Index <= 0 || end < old.Index+len(old.Raw) {
		sent, _ := sjson.SetBytes(body, "model", model)
		if askUsage {
			sent, _ = sjson.SetBytes(sent, "stream_options.include_usage", true)
		}
		return sent
	}
	name, _ := json.Marshal(model)
	const usage = `,"stream_options":{"include_usage":true}`
	sent := make([]byte, 0, len(body)+len(name)+len(usage))
	sent = append(append(sent, body[:old.Index]...), name...)
	sent = append(sent, body[old.Index+len(old.Raw):end]...)
	if addUsage {
		sent = append(sent, usage...)
	}
	sent = append(sent, body[end:]...)
	if askUsage && !addUsage {
		sent, _ = sjson.SetBytes(sent, "stream_options.include_usage", true)
	}
	return sent
}

// try calls one provider and only succeeds once the answer has visibly started well. Nothing
// is written to the client before that, so the next candidate can still take over.
func (s *Server) try(r *http.Request, c *config.Config, cand router.Candidate, client config.Format, body []byte, stream bool, session string) (*attempt, *failure) {
	var sent []byte
	usageAsked := false
	if cand.Upstream == client {
		sent = patch(body, cand.Model, stream && cand.Upstream == config.Chat)
		usageAsked = true
	} else {
		sent = translate.Request(client, cand.Upstream, cand.Model, body, stream)
		sent, _ = sjson.SetBytes(sent, "model", cand.Model)
		if cand.Upstream == config.Messages && !gjson.GetBytes(sent, "max_tokens").Exists() {
			sent, _ = sjson.SetBytes(sent, "max_tokens", 4096)
		}
	}
	if !usageAsked && stream && cand.Upstream == config.Chat {
		sent, _ = sjson.SetBytes(sent, "stream_options.include_usage", true)
	}

	ctx, cancel := context.WithCancel(r.Context())
	a := &attempt{sent: sent, cancel: cancel}
	url := strings.TrimRight(cand.Provider.Endpoints[cand.Upstream], "/") + paths[cand.Upstream]
	req, err := s.upstreamRequest(ctx, r, cand, url, sent, session)
	if err != nil {
		cancel()
		return nil, &failure{status: 502}
	}
	// One timer bounds the wait for headers, then the silence between pieces of the answer.
	a.idle = time.AfterFunc(time.Duration(c.Timeouts.HeaderSeconds)*time.Second, cancel)
	res, err := s.client.Do(req)
	if err != nil {
		a.close()
		return nil, &failure{status: 504}
	}
	a.res = res
	a.idle.Reset(time.Duration(c.Timeouts.IdleSeconds) * time.Second)
	if res.StatusCode < 200 || res.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		a.close()
		f := &failure{status: res.StatusCode, retryAfter: retryAfter(res.Header.Get("Retry-After")), body: redact(b, cand.Key.Secret)}
		f.long = tooLong(res.StatusCode, b)
		f.final = !f.long && (res.StatusCode == 400 || res.StatusCode == 422)
		if res.StatusCode < 400 {
			f.status = 502
		}
		return nil, f
	}

	if !stream {
		b, err := readAll(io.LimitReader(res.Body, maxBody), res.ContentLength)
		if err != nil || !gjson.ValidBytes(b) || errorPayload(b) {
			a.close()
			return nil, &failure{status: 502, long: err == nil && tooLong(0, b), body: redact(b, cand.Key.Secret)}
		}
		a.body = b
		return a, nil
	}

	a.lines = bufio.NewReaderSize(res.Body, 16<<10)
	for {
		line, err := a.lines.ReadBytes('\n')
		if len(line) > 0 {
			a.held = append(a.held, line)
		}
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			if errorPayload(bytes.TrimSpace(data)) {
				a.close()
				return nil, &failure{status: 502, long: tooLong(0, data), body: redact(bytes.TrimSpace(data), cand.Key.Secret)}
			}
			return a, nil
		}
		if err != nil {
			a.close()
			return nil, &failure{status: 502}
		}
		a.idle.Reset(time.Duration(c.Timeouts.IdleSeconds) * time.Second)
	}
}

// errorPayload spots an error sent with a success status.
func errorPayload(b []byte) bool {
	r := gjson.GetManyBytes(b, "type", "error")
	return r[0].String() == "error" || r[0].String() == "response.failed" || (r[1].IsObject() && !gjson.GetBytes(b, "choices").Exists())
}

func retryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}

// redact removes the provider key from anything that is passed on.
func redact(b []byte, secret string) []byte {
	if secret == "" {
		return b
	}
	return bytes.ReplaceAll(b, []byte(secret), []byte("[redacted]"))
}

// deliver writes the answer to the client and returns what it used and how it ended.
func (s *Server) deliver(w http.ResponseWriter, r *http.Request, a *attempt, cand router.Candidate, client config.Format, original []byte, stream bool) (usage.Tokens, int) {
	ctx := r.Context()
	translated := cand.Upstream != client
	var answer *translate.Answer
	if translated {
		answer = translate.NewAnswer(client, cand.Upstream, cand.Model, original, a.sent)
	}

	if !stream {
		tokens := usage.Body(cand.Upstream, a.body)
		out := a.body
		if translated {
			if out = answer.Body(ctx, a.body); len(out) == 0 {
				writeError(w, client, 502, "api_error", "the provider's answer could not be translated")
				return tokens, 502
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(out); err != nil {
			return tokens, 499
		}
		return tokens, 200
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	flush := http.NewResponseController(w)

	count := usage.Stream{Format: cand.Upstream}
	// A chat client that did not ask for usage should not get the chunk we asked for.
	hideUsage := client == config.Chat && !translated && !gjson.GetBytes(original, "stream_options.include_usage").Bool()
	dropBlank, ended, done := false, false, false

	write := func(b []byte) error {
		if _, err := w.Write(b); err != nil {
			return err
		}
		return nil
	}
	emit := func(line []byte) error {
		trimmed := bytes.TrimSpace(line)
		count.Line(trimmed)
		data, isData := bytes.CutPrefix(trimmed, []byte("data:"))
		data = bytes.TrimSpace(data)
		if isData && terminal(cand.Upstream, data) {
			ended = true
		}
		done = done || (isData && string(data) == "[DONE]")
		if !translated {
			if hideUsage && isData && usageOnly(data) {
				dropBlank = true
				return nil
			}
			if dropBlank && len(trimmed) == 0 {
				dropBlank = false
				return nil
			}
			if err := write(line); err != nil {
				return err
			}
			if len(trimmed) == 0 {
				return flush.Flush()
			}
			return nil
		}
		if !isData {
			return nil
		}
		for _, chunk := range answer.Event(ctx, data) {
			if err := write(chunk); err != nil {
				return err
			}
		}
		return flush.Flush()
	}

	for _, line := range a.held {
		if emit(line) != nil {
			return count.Tokens, 499
		}
	}
	idle := time.Duration(s.Config().Timeouts.IdleSeconds) * time.Second
	for {
		line, err := a.lines.ReadBytes('\n')
		if len(line) > 0 {
			a.idle.Reset(idle)
			if emit(line) != nil {
				return count.Tokens, 499
			}
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return count.Tokens, 499
		}
		if !errors.Is(err, io.EOF) || !ended {
			// Part of the answer is already out, so another provider cannot continue it. Say so.
			_ = write(streamError(client, "the provider stopped before the answer was complete"))
			_ = flush.Flush()
			return count.Tokens, 502
		}
		break
	}
	// Some translators only finish when they see the chat marker.
	if translated {
		if !done {
			for _, chunk := range answer.Event(ctx, []byte("[DONE]")) {
				_ = write(chunk)
			}
		}
		if client == config.Chat {
			_ = write([]byte("data: [DONE]\n\n"))
		}
	}
	_ = flush.Flush()
	return count.Tokens, 200
}

// terminal reports whether an upstream event says the answer is complete.
func terminal(f config.Format, data []byte) bool {
	switch f {
	case config.Messages:
		return gjson.GetBytes(data, "type").String() == "message_stop"
	case config.Responses:
		t := gjson.GetBytes(data, "type").String()
		return t == "response.completed" || t == "response.incomplete"
	}
	return string(data) == "[DONE]" || gjson.GetBytes(data, "choices.0.finish_reason").String() != ""
}

func usageOnly(data []byte) bool {
	choices := gjson.GetBytes(data, "choices")
	return choices.IsArray() && len(choices.Array()) == 0 && gjson.GetBytes(data, "usage").IsObject()
}

func streamError(f config.Format, msg string) []byte {
	var event string
	var v any = errorBody(f, "api_error", msg)
	switch f {
	case config.Messages:
		event = "error"
	case config.Responses:
		event = "error"
		v = map[string]any{"type": "error", "code": "upstream_interrupted", "message": msg}
	}
	b, _ := json.Marshal(v)
	if event != "" {
		return fmt.Appendf(nil, "\n\nevent: %s\ndata: %s\n\n", event, b)
	}
	return fmt.Appendf(nil, "\n\ndata: %s\n\n", b)
}
