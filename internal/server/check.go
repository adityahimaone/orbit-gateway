package server

// A test of a provider: does each key work, and which models are there at what price. It answers
// with names and numbers, never a key or what the provider wrote.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// Results of a key.
const (
	KeyOK       = "ok"
	KeyRejected = "rejected"
	KeyNoCredit = "no_credit"
	// KeyLimited is a good key that has to wait.
	KeyLimited = "limited"
	// KeyUnproven: the provider answers the same with and without a key.
	KeyUnproven = "unproven"
	KeyNoAnswer = "no_answer"
)

type CheckedKey struct {
	Key    string `json:"key"`
	Result string `json:"result"`
	Status int    `json:"status"`
	Ms     int64  `json:"ms"`
}

// FoundModel is a model the provider lists. Reference marks numbers that are not the provider's
// own but those of OpenRouter's public list for the same model.
type FoundModel struct {
	config.Model
	Reference bool `json:"reference,omitempty"`
}

// Checked is what a test found. Listed is false when the provider has no list of models.
type Checked struct {
	Provider string       `json:"provider"`
	At       int64        `json:"at"`
	Keys     []CheckedKey `json:"keys"`
	Models   []FoundModel `json:"models"`
	Listed   bool         `json:"listed"`
}

const (
	maxModels = 800
	reference = "https://openrouter.ai/api/v1/models"
	// No provider has a model of this name, so asking for it costs nothing.
	noModel = "orbit-key-check"
)

// ErrNoProvider means the config has no provider of that name.
var ErrNoProvider = errors.New("unknown provider")

// Check tests every key of a provider.
func (s *Server) Check(ctx context.Context, name string) (*Checked, error) {
	c := s.Config()
	p := c.Provider(name)
	if p == nil {
		return nil, ErrNoProvider
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out := &Checked{Provider: name, Keys: make([]CheckedKey, len(p.Keys)), Models: []FoundModel{}}

	// Some providers show their list to anyone, so a list alone does not prove a key.
	openList, _ := s.list(ctx, p, "")
	lists := make([][]byte, len(p.Keys))
	paid := make([]bool, len(p.Keys)) // a model really answered
	var wg sync.WaitGroup
	room := make(chan struct{}, 4)
	for i := range p.Keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			room <- struct{}{}
			defer func() { <-room }()
			out.Keys[i], lists[i], paid[i] = s.checkKey(ctx, p, &p.Keys[i], openList == 200)
		}()
	}
	wg.Wait()
	for _, b := range lists {
		if b != nil && !out.Listed {
			out.Listed, out.Models = true, readModels(b)
		}
	}
	s.fillIn(ctx, out.Models)
	out.At = time.Now().Unix()
	for i, k := range out.Keys {
		switch k.Result {
		case KeyOK, KeyLimited:
			s.State.Accepted(name, k.Key, paid[i])
		case KeyRejected:
			s.State.Refused(p, &p.Keys[i], 401)
		case KeyNoCredit:
			s.State.Refused(p, &p.Keys[i], 402)
		}
	}
	return out, nil
}

func (s *Server) checkKey(ctx context.Context, p *config.Provider, k *config.Key, open bool) (out CheckedKey, list []byte, paid bool) {
	start := time.Now()
	out = CheckedKey{Key: k.Label, Result: KeyNoAnswer}
	defer func() { out.Ms = time.Since(start).Milliseconds() }()
	status, b := s.list(ctx, p, k.Secret)
	out.Status = status
	if status == 200 {
		list = b
	}
	// A list says nothing about credit, so a key that ran out is tried for real.
	broke := s.State.Broke(p.Name, k.Label)
	if r := verdict(status, b); r != "" && (r != KeyOK || !open && !broke) {
		out.Result = r
		return out, list, false
	}
	if status == 0 || status >= 500 {
		return out, list, false
	}

	// No list, or one that is open to all: ask for a model that does not exist. A provider that
	// looks at the key first refuses a bad one here, which the same request without a key shows.
	status, b = s.ask(ctx, p, k.Secret, noModel)
	out.Status = status
	if r := verdict(status, b); r != "" && r != KeyOK {
		out.Result = r
		return out, list, false
	}
	if bare, body := s.ask(ctx, p, "", noModel); !broke && verdict(bare, body) == KeyRejected && status > 0 && status < 500 {
		out.Result = KeyOK
		return out, list, false
	}
	// It looks at the model first, so only a real one tells. It may write one token.
	model := noModel
	if len(p.Models) > 0 {
		model = p.Models[0].Name
	} else if found := readModels(list); len(found) > 0 {
		model = slices.MinFunc(found, func(a, b FoundModel) int { return cmp.Compare(cost(a), cost(b)) }).Name
	}
	status, b = s.ask(ctx, p, k.Secret, model)
	out.Status, out.Result = status, verdict(status, b)
	if out.Result == "" {
		out.Result = KeyUnproven
	}
	return out, list, status == 200
}

func cost(m FoundModel) float64 {
	if m.PriceIn == nil || m.PriceOut == nil {
		return math.MaxFloat64
	}
	return *m.PriceIn + *m.PriceOut
}

// verdict reads what an answer says about the key. Empty when it says nothing.
func verdict(status int, b []byte) string {
	switch status {
	case 200:
		return KeyOK
	case 401, 403:
		return KeyRejected
	case 402:
		return KeyNoCredit
	case 429:
		return KeyLimited
	case 400:
		// Gemini calls a wrong key a bad request.
		if t := strings.ToLower(gjson.GetBytes(b, "error.message").String() + gjson.GetBytes(b, "0.error.message").String()); strings.Contains(t, "api key") {
			return KeyRejected
		}
	}
	return ""
}

// side picks the format whose address is used for a test.
func side(p *config.Provider) (config.Format, string) {
	for _, f := range []config.Format{config.Chat, config.Responses, config.Messages} {
		if u, ok := p.Endpoints[f]; ok {
			return f, strings.TrimRight(u, "/")
		}
	}
	return "", ""
}

func (s *Server) list(ctx context.Context, p *config.Provider, secret string) (int, []byte) {
	f, base := side(p)
	u := base + "/models"
	if f == config.Messages {
		u = base + "/v1/models?limit=1000"
	}
	return s.fetch(ctx, p, f, secret, http.MethodGet, u, nil)
}

func (s *Server) ask(ctx context.Context, p *config.Provider, secret, model string) (int, []byte) {
	f, base := side(p)
	body := []byte(`{"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	if f == config.Responses {
		body = []byte(`{"max_output_tokens":16,"input":"hi"}`)
	}
	body, _ = sjson.SetBytes(body, "model", model)
	return s.fetch(ctx, p, f, secret, http.MethodPost, base+paths[f], body)
}

// fetch makes one call. Status 0 means that nobody answered. An empty secret sends none.
func (s *Server) fetch(ctx context.Context, p *config.Provider, f config.Format, secret, method, url string, body []byte) (int, []byte) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if p != nil {
		signIn(req, p, f, secret)
		if secret == "" {
			req.Header.Del("Authorization")
			req.Header.Del("x-api-key")
		}
		if f == config.Messages {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		for k, v := range p.Headers {
			// A header of the config may hold a key as well.
			if secret != "" {
				req.Header.Set(k, v)
			}
		}
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return 0, nil
	}
	return res.StatusCode, b
}

// readModels reads the lists of OpenAI compatible providers and of Anthropic. Prices come as USD
// per token, in text, from those that give any.
func readModels(b []byte) []FoundModel {
	out := []FoundModel{}
	list := gjson.GetBytes(b, "data")
	if !list.IsArray() {
		list = gjson.ParseBytes(b)
	}
	seen := map[string]bool{}
	for _, m := range list.Array() {
		name := strings.TrimPrefix(m.Get("id").String(), "models/")
		if name == "" || len(name) > 120 || seen[name] || len(out) == maxModels || !writes(m) {
			continue
		}
		seen[name] = true
		f := FoundModel{Model: config.Model{Name: name, Context: contextOf(m)}}
		f.PriceIn, f.PriceOut = perMillion(m.Get("pricing.prompt")), perMillion(m.Get("pricing.completion"))
		if f.PriceIn == nil || f.PriceOut == nil {
			f.PriceIn, f.PriceOut = nil, nil
		} else {
			f.CacheRead, f.CacheWrite = perMillion(m.Get("pricing.input_cache_read")), perMillion(m.Get("pricing.input_cache_write"))
		}
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b FoundModel) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// writes leaves out models that the provider itself says do not answer with text.
func writes(m gjson.Result) bool {
	if o := m.Get("architecture.output_modalities"); o.IsArray() && !strings.Contains(o.Raw, `"text"`) {
		return false
	}
	c := m.Get("capabilities.completion_chat")
	return !c.Exists() || c.Bool()
}

// contextOf takes the smallest of the lengths a provider names.
func contextOf(m gjson.Result) int {
	n := 0
	for _, f := range []string{"context_length", "top_provider.context_length", "context_window", "max_context_length", "max_input_tokens"} {
		if v := int(m.Get(f).Int()); v > 0 && v < 1e9 && (n == 0 || v < n) {
			n = v
		}
	}
	return n
}

func perMillion(v gjson.Result) *float64 {
	n, err := strconv.ParseFloat(v.String(), 64)
	// OpenRouter marks a price that depends on the request with -1.
	if err != nil || n < 0 || n > 1 || math.IsNaN(n) {
		return nil
	}
	n = math.Round(n*1e12) / 1e6
	return &n
}

// plain makes names comparable: without the maker, and with dashes for the dots that some write.
func plain(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	return strings.ReplaceAll(strings.ToLower(name), ".", "-")
}

// fillIn gives models without a price or a length those of OpenRouter's public list, marked as
// such. Nothing about this gateway is sent along.
func (s *Server) fillIn(ctx context.Context, models []FoundModel) {
	if !slices.ContainsFunc(models, func(m FoundModel) bool { return m.PriceIn == nil || m.Context == 0 }) {
		return
	}
	if _, err := url.Parse(s.referenceURL); err != nil || s.referenceURL == "" {
		return
	}
	status, b := s.fetch(ctx, nil, "", "", http.MethodGet, s.referenceURL, nil)
	if status != 200 {
		return
	}
	known := map[string]FoundModel{}
	for _, m := range readModels(b) {
		// A variant such as ":free" has a price of its own.
		if !strings.Contains(m.Name, ":") {
			known[plain(m.Name)] = m
		}
	}
	for i := range models {
		m := &models[i]
		k, ok := known[plain(m.Name)]
		if !ok {
			continue
		}
		if m.PriceIn == nil && k.PriceIn != nil {
			m.PriceIn, m.PriceOut, m.CacheRead, m.CacheWrite, m.Reference = k.PriceIn, k.PriceOut, k.CacheRead, k.CacheWrite, true
		}
		if m.Context == 0 && k.Context > 0 {
			m.Context, m.Reference = k.Context, true
		}
	}
}
