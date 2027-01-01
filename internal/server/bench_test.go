package server

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
)

func benchRun(b *testing.B, path string, size int, stream bool, par int) {
	chunk := `{"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"hello "},"finish_reason":null}]}`
	var sse strings.Builder
	for range 200 {
		sse.WriteString("data: " + chunk + "\n\n")
	}
	sse.WriteString("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":200}}\n\ndata: [DONE]\n\n")
	all := sse.String()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, all)
			return
		}
		fmt.Fprint(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	}))
	defer up.Close()
	price := 1.0
	c := &config.Config{Timeouts: config.Timeouts{HeaderSeconds: 5, IdleSeconds: 5},
		Providers: []config.Provider{{Name: "a", Endpoints: map[config.Format]string{config.Chat: up.URL},
			Keys: []config.Key{{Label: "k", Weight: 1, Secret: "s"}}, Models: []config.Model{{Name: "m", PriceIn: &price, PriceOut: &price}}}},
		Combos:    []config.Combo{{Name: "main", Strategy: "fallback", Steps: []config.Step{{Provider: "a", Model: "m"}}}},
		AgentKeys: []config.AgentKey{{Name: "me", Hash: hashOf(testKey)}}}
	l, err := ledger.Open(filepath.Join(b.TempDir(), "g.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	s := New(c, l, slog.New(slog.DiscardHandler))
	h := httptest.NewServer(s.Public())
	defer h.Close()
	// Many short messages, as a coding agent sends them.
	var msgs []string
	for range size / 1000 {
		msgs = append(msgs, `{"role":"user","content":"`+strings.Repeat("word ", 195)+`"}`)
	}
	if len(msgs) == 0 {
		msgs = []string{`{"role":"user","content":"hi"}`}
	}
	body := fmt.Sprintf(`{"model":"main","max_tokens":100,"stream":%v,"messages":[%s]}`, stream, strings.Join(msgs, ","))
	cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 200}}
	b.ReportAllocs()
	b.SetParallelism(par)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest("POST", h.URL+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+testKey)
			res, err := cl.Do(req)
			if err != nil {
				b.Error(err)
				return
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode != 200 {
				b.Error(res.Status)
				return
			}
		}
	})
}

func BenchmarkSmall(b *testing.B)    { benchRun(b, "/v1/chat/completions", 100, false, 1) }
func BenchmarkSmallPar(b *testing.B) { benchRun(b, "/v1/chat/completions", 100, false, 25) }
func BenchmarkBig(b *testing.B)      { benchRun(b, "/v1/chat/completions", 200000, true, 1) }
func BenchmarkMsgSmall(b *testing.B) { benchRun(b, "/v1/messages", 100, true, 1) }
func BenchmarkMsgBig(b *testing.B)   { benchRun(b, "/v1/messages", 200000, true, 1) }
