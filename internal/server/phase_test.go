package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func say(text string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000000,"completion_tokens":0}}`, text)
	}
}

const ask = `{"model":"main","messages":[{"role":"user","content":"2+2?"}]}`

func TestFusionGivesTheJudgeEveryAnswer(t *testing.T) {
	a, b := upstream(t, say("four")), upstream(t, say("verdict"))
	g, s := gateway(t, a, b, func(c *config.Config) {
		c.Combos[0].Strategy = "fusion"
		c.Combos[0].Steps = []config.Step{{Provider: "a", Model: "m-a"}, {Provider: "a", Model: "m-a2"}, {Provider: "b", Model: "m-b"}}
	})
	code, body := call(t, g, "/v1/chat/completions", ask)
	if code != 200 || !strings.Contains(body, "verdict") {
		t.Fatalf("%d %s", code, body)
	}
	if a.calls.Load() != 2 || b.calls.Load() != 1 {
		t.Fatalf("calls = %d, %d", a.calls.Load(), b.calls.Load())
	}
	note := gjson.Get(b.last.Load().(string), "messages.1.content").String()
	if strings.Count(note, "<answer>\nfour") != 2 {
		t.Errorf("judge got %q", note)
	}
	var n int64
	for _, d := range days(t, s) {
		n += d.Requests
	}
	if n != 3 {
		t.Errorf("every call is paid for, recorded %d", n)
	}

	// Tool calls can not be merged, so such a request only goes to the judge.
	code, _ = call(t, g, "/v1/chat/completions", `{"model":"main","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f"}}]}`)
	if code != 200 || a.calls.Load() != 2 || b.calls.Load() != 2 {
		t.Errorf("tools: %d, calls = %d, %d", code, a.calls.Load(), b.calls.Load())
	}
}

func TestSmartSendsSmallRequestsToTheCheapestStep(t *testing.T) {
	a, b := upstream(t, say("a")), upstream(t, say("b"))
	cheap := 0.1
	g, _ := gateway(t, a, b, func(c *config.Config) {
		c.Combos[0].Strategy, c.Combos[0].LightMaxChars = "smart", 200
		c.Providers[1].Models[0].PriceIn, c.Providers[1].Models[0].PriceOut = &cheap, &cheap
	})
	if _, body := call(t, g, "/v1/chat/completions", ask); !strings.Contains(body, `"b"`) {
		t.Errorf("small: %s", body)
	}
	long := `{"model":"main","messages":[{"role":"user","content":"` + strings.Repeat("x", 300) + `"}]}`
	if _, body := call(t, g, "/v1/chat/completions", long); !strings.Contains(body, `"a"`) {
		t.Errorf("long: %s", body)
	}
	tools := `{"model":"main","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f"}}]}`
	if _, body := call(t, g, "/v1/chat/completions", tools); !strings.Contains(body, `"a"`) {
		t.Errorf("tools: %s", body)
	}
}

func TestOverBudgetGoesToTheFreeCombo(t *testing.T) {
	a, b := upstream(t, say("paid")), upstream(t, say("free"))
	zero := 0.0
	g, _ := gateway(t, a, b, func(c *config.Config) {
		c.Providers[1].Models = append(c.Providers[1].Models, config.Model{Name: "gratis", PriceIn: &zero, PriceOut: &zero})
		c.Combos = append(c.Combos, config.Combo{Name: "free", Strategy: "fallback", Steps: []config.Step{{Provider: "b", Model: "gratis"}}})
		c.AgentKeys[0].DailyBudgetUSD, c.AgentKeys[0].OverBudgetCombo = 0.5, "free"
		c.AgentKeys[0].Combos = []string{"main"}
	})
	if _, body := call(t, g, "/v1/chat/completions", ask); !strings.Contains(body, "paid") {
		t.Fatal(body)
	}
	if code, body := call(t, g, "/v1/chat/completions", ask); code != 200 || !strings.Contains(body, "free") {
		t.Errorf("%d %s", code, body)
	}
}

func TestAdminTestNeedsItsHeader(t *testing.T) {
	a, b := upstream(t, say("ok")), upstream(t, status(402, `{"error":{"message":"no credit"}}`))
	_, s := gateway(t, a, b, nil)
	admin := httptest.NewServer(s.Admin())
	defer admin.Close()
	for _, header := range []string{"", "1"} {
		req, _ := http.NewRequest("POST", admin.URL+"/admin/test?model=main", nil)
		if header != "" {
			req.Header.Set("X-Orbit-Gateway", header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var buf strings.Builder
		_, _ = fmt.Fprint(&buf, res.StatusCode)
		body := make([]byte, 2048)
		n, _ := res.Body.Read(body)
		res.Body.Close()
		out := string(body[:n])
		if header == "" && (res.StatusCode != 403 || a.calls.Load() != 0) {
			t.Errorf("without header: %d", res.StatusCode)
		}
		if header == "1" && (gjson.Get(out, "results.0.status").Int() != 200 || gjson.Get(out, "results.1.status").Int() != 402 || strings.Contains(out, "secret-")) {
			t.Errorf("results: %s", out)
		}
	}
}
