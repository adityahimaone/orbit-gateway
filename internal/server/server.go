// Package server is the HTTP side of the gateway.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/router"
)

const maxBody = 32 << 20

// Server holds the running gateway. The config can be swapped while requests are served.
type Server struct {
	cfg    atomic.Pointer[config.Config]
	State  *router.State
	Ledger *ledger.Ledger
	Log    *slog.Logger
	client *http.Client

	mu       sync.Mutex
	window   map[string]*minute
	watchers map[chan []byte]struct{}
	running  map[string]int            // requests in progress per agent key
	places   map[string][]ledger.Place // countries per agent key, by keyID
	refused  refusals

	// referenceURL lists public prices and limits for models whose own provider names none.
	referenceURL string
}

type minute struct {
	start time.Time
	n     int
}

// New makes a server.
func New(c *config.Config, l *ledger.Ledger, log *slog.Logger) *Server {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 16
	// A tool is often quiet for minutes between requests. A kept connection saves a new TLS handshake.
	t.IdleConnTimeout = 5 * time.Minute
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	s := &Server{
		State: router.NewState(), Ledger: l, Log: log, window: map[string]*minute{}, running: map[string]int{}, watchers: map[chan []byte]struct{}{}, referenceURL: reference,
		// A redirect would carry the provider key to another address, so none is followed.
		client: &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	s.cfg.Store(c)
	s.places, _ = l.Places(context.Background())
	if s.places == nil {
		s.places = map[string][]ledger.Place{}
	}
	return s
}

// SetConfig swaps the configuration, for reloads.
func (s *Server) SetConfig(c *config.Config) { s.State.Moved(s.cfg.Swap(c), c) }

// Config returns the configuration in use.
func (s *Server) Config() *config.Config { return s.cfg.Load() }

// Public serves agents. It is the only handler meant to be reachable from outside.
func (s *Server) Public() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /v1/chat/completions", s.auth(s.proxy(config.Chat)))
	m.HandleFunc("POST /v1/messages", s.auth(s.proxy(config.Messages)))
	m.HandleFunc("POST /v1/responses", s.auth(s.proxy(config.Responses)))
	m.HandleFunc("POST /v1/messages/count_tokens", s.auth(s.countTokens))
	m.HandleFunc("POST /v1/embeddings", s.auth(s.embeddings))
	m.HandleFunc("GET /v1/models", s.auth(s.models))
	return m
}

// Admin serves the owner on loopback.
func (s *Server) Admin() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /admin/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "cooling": s.State.Health()})
	})
	m.HandleFunc("GET /admin/stats", func(w http.ResponseWriter, r *http.Request) {
		days, err := s.Ledger.Days(r.Context(), 30)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "ledger unavailable"})
			return
		}
		writeJSON(w, 200, map[string]any{"days": days, "cooling": s.State.Health()})
	})
	m.HandleFunc("GET /admin/explain", s.explain)
	m.HandleFunc("GET /admin/log", s.tail)
	m.HandleFunc("POST /admin/test", s.test)
	return m
}

// explain shows where a request would go, without calling any provider.
func (s *Server) explain(w http.ResponseWriter, r *http.Request) {
	c := s.Config()
	q := r.URL.Query()
	format := config.Format(q.Get("format"))
	if format == "" {
		format = config.Chat
	}
	combo, err := router.Resolve(c, q.Get("model"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	var agent *config.AgentKey
	for i := range c.AgentKeys {
		if c.AgentKeys[i].Name == q.Get("key") {
			agent = &c.AgentKeys[i]
		}
	}
	plan, skipped := s.State.Plan(c, combo, format, agent, q.Get("session"))
	type step struct {
		Provider   string        `json:"provider"`
		Key        string        `json:"key"`
		Model      string        `json:"model"`
		Upstream   config.Format `json:"upstream"`
		Translated bool          `json:"translated"`
	}
	steps := []step{}
	for _, p := range plan {
		steps = append(steps, step{p.Provider.Name, p.Key.Label, p.Model, p.Upstream, p.Upstream != format})
	}
	writeJSON(w, 200, map[string]any{"combo": combo.Name, "strategy": combo.Strategy, "steps": steps, "skipped": skipped})
}

type agentKey struct{}

// auth accepts the key as a bearer token or x-api-key, like the providers themselves.
func (s *Server) auth(next func(http.ResponseWriter, *http.Request, *config.AgentKey)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			key = b
		}
		sum := sha256.Sum256([]byte(key))
		have := []byte(hex.EncodeToString(sum[:]))
		c := s.Config()
		var found *config.AgentKey
		for i := range c.AgentKeys {
			if subtle.ConstantTimeCompare(have, []byte(strings.ToLower(c.AgentKeys[i].Hash))) == 1 {
				found = &c.AgentKeys[i]
			}
		}
		format := formatOf(r.URL.Path)
		if found == nil || found.Disabled || key == "" {
			s.refuse()
			writeError(w, format, 401, "authentication_error", "unknown or disabled gateway key")
			return
		}
		limit := found.RequestsPerMinute
		if limit <= 0 {
			limit = c.Limits.RequestsPerMinute
		}
		if limit > 0 && !s.within(found.Name, limit) {
			w.Header().Set("Retry-After", "60")
			writeError(w, format, 429, "rate_limit_error", "this gateway key is over its requests per minute")
			return
		}
		if !s.enter(found.Name, c.Limits.Concurrent) {
			w.Header().Set("Retry-After", "5")
			writeError(w, format, 429, "rate_limit_error", "this gateway key has too many requests running at once")
			return
		}
		defer s.leave(found.Name)
		s.seen(r, found)
		next(w, r, found)
	}
}

func (s *Server) within(name string, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.window[name]
	if m == nil || time.Since(m.start) >= time.Minute {
		m = &minute{start: time.Now()}
		s.window[name] = m
	}
	m.n++
	return m.n <= limit
}

func (s *Server) models(w http.ResponseWriter, _ *http.Request, a *config.AgentKey) {
	c := s.Config()
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Type    string `json:"type"`
		Name    string `json:"display_name"`
		OwnedBy string `json:"owned_by"`
	}
	list := []model{}
	seen := map[string]bool{}
	add := func(n, owner string) {
		if !seen[n] {
			seen[n] = true
			list = append(list, model{n, "model", "model", n, owner})
		}
	}
	for i := range c.Combos {
		if router.Allowed(a, &c.Combos[i]) {
			add(c.Combos[i].Name, "orbit-gateway")
		}
	}
	// A key limited to combos may not name a model directly, so none is offered to it.
	if len(a.Combos) == 0 {
		for _, p := range c.Providers {
			if p.Disabled || (a.NoTraining && p.Trains()) {
				continue
			}
			for _, m := range p.Models {
				add(p.Name+"/"+m.Name, p.Name)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": list, "has_more": false})
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := readAll(http.MaxBytesReader(w, r.Body, maxBody), r.ContentLength)
	if err != nil || !gjson.ValidBytes(b) {
		writeError(w, formatOf(r.URL.Path), 400, "invalid_request_error", "the body must be JSON of at most 32 MB")
		return nil, false
	}
	return b, true
}

// readAll reads into one buffer of the announced size, so a long prompt is not copied again
// and again as the buffer grows. The size is only a hint, and a large one is not trusted up front.
func readAll(r io.Reader, size int64) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, min(max(size, 0), 4<<20)+bytes.MinRead))
	_, err := buf.ReadFrom(r)
	return buf.Bytes(), err
}

func formatOf(path string) config.Format {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return config.Messages
	case strings.HasPrefix(path, "/v1/responses"):
		return config.Responses
	}
	return config.Chat
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// errorBody shapes an error the way the client's format expects it.
func errorBody(f config.Format, kind, msg string) map[string]any {
	e := map[string]any{"type": kind, "message": msg}
	if f == config.Messages {
		return map[string]any{"type": "error", "error": e}
	}
	return map[string]any{"error": e}
}

func writeError(w http.ResponseWriter, f config.Format, status int, kind, msg string) {
	writeJSON(w, status, errorBody(f, kind, msg))
}

// record writes the ledger even when the client has already gone.
func (s *Server) record(e ledger.Entry) {
	s.publish(e)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Ledger.Add(ctx, e); err != nil {
		s.Log.Error("ledger write failed", "error", err.Error())
	}
}
