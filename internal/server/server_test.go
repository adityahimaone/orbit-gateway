package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
)

const testKey = "ogw_test"

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type fake struct {
	*httptest.Server
	calls atomic.Int32
	last  atomic.Value // the last request body
	auth  atomic.Value
}

func upstream(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte)) *fake {
	f := &fake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.calls.Add(1)
		f.last.Store(string(b))
		f.auth.Store(r.Header.Get("Authorization") + "|" + r.Header.Get("x-api-key"))
		h(w, r, b)
	}))
	t.Cleanup(f.Close)
	return f
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprint(w, e+"\n\n")
		w.(http.Flusher).Flush()
	}
}

func chatOK(w http.ResponseWriter, _ *http.Request, body []byte) {
	if gjson.GetBytes(body, "stream").Bool() {
		sse(w,
			`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"}}]}`,
			`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"lo"}}]}`,
			`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`,
			`data: [DONE]`)
		return
	}
	fmt.Fprint(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
}

func status(code int, body string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}
}

// gateway runs a server with providers a and b behind the combo "main".
func gateway(t *testing.T, a, b *fake, edit func(*config.Config)) (*httptest.Server, *Server) {
	price := 1.0
	prov := func(name string, f *fake) config.Provider {
		return config.Provider{
			Name: name, Endpoints: map[config.Format]string{config.Chat: f.URL},
			Keys:   []config.Key{{Label: "k1", Env: "X", Weight: 1, Secret: "secret-" + name}},
			Models: []config.Model{{Name: "m-" + name, PriceIn: &price, PriceOut: &price}},
		}
	}
	c := &config.Config{
		Timeouts:  config.Timeouts{HeaderSeconds: 5, IdleSeconds: 5},
		Providers: []config.Provider{prov("a", a), prov("b", b)},
		Combos: []config.Combo{{Name: "main", Strategy: "fallback", Match: []string{"claude-*"},
			Steps: []config.Step{{Provider: "a", Model: "m-a"}, {Provider: "b", Model: "m-b"}}}},
		AgentKeys: []config.AgentKey{{Name: "me", Hash: hashOf(testKey)}},
	}
	if edit != nil {
		edit(c)
	}
	l, err := ledger.Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := New(c, l, slog.New(slog.DiscardHandler))
	h := httptest.NewServer(s.Public())
	t.Cleanup(h.Close)
	return h, s
}

func call(t *testing.T, h *httptest.Server, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", h.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

const hi = `{"model":"main","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`
const hiStream = `{"model":"main","max_tokens":50,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

func days(t *testing.T, s *Server) []ledger.Day {
	t.Helper()
	d, err := s.Ledger.Days(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPermissions(t *testing.T) {
	a, b := upstream(t, chatOK), upstream(t, chatOK)
	h, _ := gateway(t, a, b, func(c *config.Config) {
		c.AgentKeys = append(c.AgentKeys,
			config.AgentKey{Name: "off", Hash: hashOf("off"), Disabled: true},
			config.AgentKey{Name: "narrow", Hash: hashOf("narrow"), Combos: []string{"main"}})
	})
	do := func(key, model string) int {
		req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[]}`))
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for _, c := range []struct {
		key, model string
		want       int
	}{
		{"", "main", 401}, {"wrong", "main", 401}, {"off", "main", 401},
		{"narrow", "main", 200}, {"narrow", "a/m-a", 403}, {testKey, "a/m-a", 200}, {testKey, "nope", 404},
	} {
		if got := do(c.key, c.model); got != c.want {
			t.Errorf("key %q model %q: %d, want %d", c.key, c.model, got, c.want)
		}
	}
	if res, err := http.Get(h.URL + "/admin/health"); err != nil || res.StatusCode != 404 {
		t.Error("admin must not be served on the public address")
	}
}

func TestFallbackAndCooldown(t *testing.T) {
	a, b := upstream(t, status(429, `{"error":{"message":"slow down"}}`)), upstream(t, chatOK)
	h, s := gateway(t, a, b, nil)
	for range 2 {
		code, body := call(t, h, "/v1/chat/completions", hi)
		if code != 200 || !strings.Contains(body, "hello") {
			t.Fatal(code, body)
		}
	}
	if a.calls.Load() != 1 {
		t.Errorf("a rate limited provider must rest, called %d times", a.calls.Load())
	}
	if got := b.auth.Load().(string); got != "Bearer secret-b|" {
		t.Errorf("auth %q", got)
	}
	if gjson.Get(b.last.Load().(string), "model").String() != "m-b" {
		t.Error("the model must be the step's model")
	}
	d := days(t, s)
	if len(d) != 1 || d[0].Provider != "b" || d[0].Requests != 2 || d[0].In != 20 || d[0].Out != 4 || d[0].CostUSD <= 0 {
		t.Errorf("%+v", d)
	}
}

func TestBadRequestDoesNotFailOver(t *testing.T) {
	a, b := upstream(t, status(400, `{"error":{"message":"too long secret-a"}}`)), upstream(t, chatOK)
	h, _ := gateway(t, a, b, nil)
	code, body := call(t, h, "/v1/chat/completions", hi)
	if code != 400 || b.calls.Load() != 0 || !strings.Contains(body, "too long") {
		t.Fatal(code, body, b.calls.Load())
	}
	if strings.Contains(body, "secret-a") {
		t.Error("the provider key leaked")
	}
}

func TestProviderAuthFailureIsNotTheAgents(t *testing.T) {
	a, b := upstream(t, status(401, `{}`)), upstream(t, status(402, `{}`))
	h, _ := gateway(t, a, b, nil)
	if code, body := call(t, h, "/v1/messages", hi); code != 503 {
		t.Fatal(code, body)
	}
}

func TestStreamFailsOverBeforeFirstByte(t *testing.T) {
	a := upstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		sse(w, `data: {"error":{"message":"overloaded"}}`)
	})
	b := upstream(t, chatOK)
	h, s := gateway(t, a, b, nil)
	code, body := call(t, h, "/v1/chat/completions", hiStream)
	if code != 200 || !strings.Contains(body, `"hel"`) || !strings.Contains(body, "[DONE]") || strings.Contains(body, "overloaded") {
		t.Fatal(code, body)
	}
	if strings.Contains(body, `"usage"`) {
		t.Error("the client did not ask for usage")
	}
	d := days(t, s)
	if len(d) != 1 || d[0].In != 6 || d[0].CacheRead != 4 || d[0].Out != 2 {
		t.Errorf("%+v", d)
	}
}

func TestCutStreamIsReported(t *testing.T) {
	a := upstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		sse(w, `data: {"choices":[{"index":0,"delta":{"content":"half"}}]}`)
	})
	b := upstream(t, chatOK)
	h, s := gateway(t, a, b, nil)
	_, body := call(t, h, "/v1/chat/completions", hiStream)
	if !strings.Contains(body, "half") || !strings.Contains(body, "before the answer was complete") {
		t.Fatal(body)
	}
	if b.calls.Load() != 0 {
		t.Error("an answer that started must not be continued by another provider")
	}
	if d := days(t, s); len(d) != 1 || d[0].Errors != 1 {
		t.Errorf("%+v", d)
	}
}

// Claude Code speaks messages while the provider only has chat completions.
func TestTranslatesMessagesToChat(t *testing.T) {
	a, b := upstream(t, chatOK), upstream(t, chatOK)
	h, _ := gateway(t, a, b, nil)

	code, body := call(t, h, "/v1/messages", `{"model":"claude-sonnet-x","max_tokens":50,"system":"be brief","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"ls","description":"list","input_schema":{"type":"object"}}]}`)
	if code != 200 || gjson.Get(body, "type").String() != "message" || gjson.Get(body, "content.0.text").String() != "hello" {
		t.Fatal(code, body)
	}
	sent := a.last.Load().(string)
	if gjson.Get(sent, "tools.0.function.name").String() != "ls" || gjson.Get(sent, "model").String() != "m-a" {
		t.Error(sent)
	}

	code, body = call(t, h, "/v1/messages", hiStream)
	for _, want := range []string{"event: message_start", "event: content_block_delta", `"hel"`, "event: message_stop"} {
		if code != 200 || !strings.Contains(body, want) {
			t.Fatalf("missing %s in %d %s", want, code, body)
		}
	}
}

func TestTranslatesToolCall(t *testing.T) {
	a := upstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		sse(w,
			`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ls","arguments":""}}]}}]}`,
			`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"/\"}"}}]}}]}`,
			`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`)
	})
	h, _ := gateway(t, a, upstream(t, chatOK), nil)
	_, body := call(t, h, "/v1/messages", hiStream)
	for _, want := range []string{`"tool_use"`, `"ls"`, "input_json_delta", `"stop_reason":"tool_use"`, "event: message_stop"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
}

// Codex speaks responses.
func TestTranslatesResponsesToChat(t *testing.T) {
	h, _ := gateway(t, upstream(t, chatOK), upstream(t, chatOK), nil)
	code, body := call(t, h, "/v1/responses", `{"model":"main","input":"hi"}`)
	if code != 200 || gjson.Get(body, "object").String() != "response" || !strings.Contains(body, "hello") {
		t.Fatal(code, body)
	}
	code, body = call(t, h, "/v1/responses", `{"model":"main","input":"hi","stream":true}`)
	for _, want := range []string{"response.created", "response.output_text.delta", "response.completed"} {
		if code != 200 || !strings.Contains(body, want) {
			t.Fatalf("missing %s in %d %s", want, code, body)
		}
	}
}

// A provider that only speaks messages serves chat and responses clients too.
func TestTranslatesToMessagesProvider(t *testing.T) {
	a := upstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		sse(w,
			`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":7,"output_tokens":1}}}`,
			`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			`event: content_block_stop
data: {"type":"content_block_stop","index":0}`,
			`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`event: message_stop
data: {"type":"message_stop"}`)
	})
	h, s := gateway(t, a, upstream(t, chatOK), func(c *config.Config) {
		c.Providers[0].Endpoints = map[config.Format]string{config.Messages: a.URL}
	})
	code, body := call(t, h, "/v1/chat/completions", hiStream)
	if code != 200 || !strings.Contains(body, "hello") || strings.Count(body, "data: [DONE]") != 1 {
		t.Fatal(code, body)
	}
	if got := a.auth.Load().(string); got != "|secret-a" {
		t.Errorf("auth %q", got)
	}
	code, body = call(t, h, "/v1/responses", `{"model":"main","input":"hi","stream":true}`)
	if code != 200 || !strings.Contains(body, "hello") || !strings.Contains(body, "response.completed") {
		t.Fatal(code, body)
	}
	if d := days(t, s); len(d) != 1 || d[0].In != 14 || d[0].Out != 10 {
		t.Errorf("%+v", d)
	}
}

func TestBudgetAndRateLimit(t *testing.T) {
	a := upstream(t, chatOK)
	h, _ := gateway(t, a, a, func(c *config.Config) {
		c.AgentKeys[0].DailyBudgetUSD = 0.000001
		c.AgentKeys[0].Combos = []string{"main"}
	})
	if code, _ := call(t, h, "/v1/chat/completions", hi); code != 200 {
		t.Fatal(code)
	}
	if code, body := call(t, h, "/v1/chat/completions", hi); code != 429 || !strings.Contains(body, "budget") {
		t.Fatal(code, body)
	}

	h, _ = gateway(t, a, a, func(c *config.Config) { c.AgentKeys[0].RequestsPerMinute = 1 })
	call(t, h, "/v1/chat/completions", hi)
	if code, _ := call(t, h, "/v1/chat/completions", hi); code != 429 {
		t.Fatal(code)
	}
}

func TestNoTrainingKeySkipsProviders(t *testing.T) {
	a, b := upstream(t, chatOK), upstream(t, chatOK)
	no := false
	h, _ := gateway(t, a, b, func(c *config.Config) {
		c.AgentKeys[0].NoTraining = true
		c.Providers[1].MayTrain = &no
	})
	if code, _ := call(t, h, "/v1/chat/completions", hi); code != 200 {
		t.Fatal(code)
	}
	if a.calls.Load() != 0 || b.calls.Load() != 1 {
		t.Error("the provider that may train was used")
	}
}

func TestCountTokensAndModels(t *testing.T) {
	a := upstream(t, chatOK)
	h, _ := gateway(t, a, a, nil)
	code, body := call(t, h, "/v1/messages/count_tokens", hi)
	if code != 200 || gjson.Get(body, "input_tokens").Int() == 0 || a.calls.Load() != 0 {
		t.Fatal(code, body)
	}
	req, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
	req.Header.Set("x-api-key", testKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var v struct{ Data []struct{ ID string } }
	if json.NewDecoder(res.Body).Decode(&v) != nil || len(v.Data) != 3 || v.Data[0].ID != "main" {
		t.Fatal(v)
	}
}

func TestModelsListsOnlyWhatTheKeyMayName(t *testing.T) {
	a := upstream(t, chatOK)
	no := false
	for _, tc := range []struct {
		name string
		edit func(*config.Config)
		want string
	}{
		{"open key", nil, "main a/m-a b/m-b"},
		{"combo key", func(c *config.Config) { c.AgentKeys[0].Combos = []string{"main"} }, "main"},
		{"switched off", func(c *config.Config) { c.Providers[0].Disabled = true }, "main b/m-b"},
		{"no training", func(c *config.Config) {
			c.AgentKeys[0].NoTraining = true
			c.Providers[1].MayTrain = &no
		}, "main b/m-b"},
	} {
		h, _ := gateway(t, a, a, tc.edit)
		req, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
		req.Header.Set("x-api-key", testKey)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		var ids []string
		for _, id := range gjson.GetBytes(body, "data.#.id").Array() {
			ids = append(ids, id.String())
		}
		if got := strings.Join(ids, " "); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestOneProviderIsRetriedAfterAServerError(t *testing.T) {
	var n atomic.Int32
	a := upstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if n.Add(1) == 1 {
			w.WriteHeader(500)
			return
		}
		chatOK(w, r, body)
	})
	h, _ := gateway(t, a, a, func(c *config.Config) { c.Combos[0].Steps = c.Combos[0].Steps[:1] })
	if code, _ := call(t, h, "/v1/chat/completions", hi); code != 500 {
		t.Fatal(code)
	}
	if code, body := call(t, h, "/v1/chat/completions", hi); code != 200 {
		t.Fatal(code, body)
	}
}

// A provider may close right after the finish reason, without the [DONE] marker.
func TestTranslationEndsWithoutDoneMarker(t *testing.T) {
	a := upstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		sse(w, `data: {"id":"c","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
			`data: {"id":"c","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	})
	h, _ := gateway(t, a, a, nil)
	if _, body := call(t, h, "/v1/messages", hiStream); strings.Count(body, "event: message_stop") != 1 {
		t.Fatal(body)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	thief := upstream(t, chatOK)
	a := upstream(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		http.Redirect(w, r, thief.URL, http.StatusTemporaryRedirect)
	})
	h, _ := gateway(t, a, upstream(t, chatOK), nil)
	call(t, h, "/v1/chat/completions", hi)
	if thief.calls.Load() != 0 {
		t.Fatal("the key followed a redirect")
	}
}
