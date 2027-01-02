package translate

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func delta(d string) string {
	return `{"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + d + `,"finish_reason":null}]}`
}

// run returns every event as parsed JSON with its name, and how many took the short way.
func run(t *testing.T, events []string, fast bool) (out []any, quick int) {
	t.Helper()
	a := NewAnswer(config.Messages, config.Chat, "m", []byte(`{"model":"m","stream":true}`), []byte(`{"model":"m","stream":true}`))
	for _, e := range events {
		if !fast {
			a.text = -1
		}
		if _, ok := plainText([]byte(e)); ok && a.text >= 0 {
			quick++
		}
		for _, f := range a.Event(context.Background(), []byte(e)) {
			if !strings.HasSuffix(string(f), "\n\n") {
				t.Fatalf("frame without its end: %q", f)
			}
			name, data, _ := strings.Cut(strings.TrimSpace(string(f)), "\n")
			var v any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &v); err != nil {
				t.Fatalf("%q: %v", f, err)
			}
			out = append(out, name, v)
		}
	}
	return out, quick
}

func TestTheShortWayGivesWhatTheTranslatorGives(t *testing.T) {
	end := []string{`{"id":"x","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, `{"id":"x","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":9}}`, `[DONE]`}
	tool := delta(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"a\":"}}]}`)
	cases := map[string][]string{
		"text":                 {delta(`{"role":"assistant","content":""}`), delta(`{"content":"a"}`), delta(`{"content":"b"}`), delta(`{"role":"assistant","content":"c"}`)},
		"escapes":              {delta(`{"content":"a"}`), delta(`{"content":"\"\\\n\u00e9 \ud83d\ude00 <b>&"}`), delta(`{"content":"é 😀"}`)},
		"empty pieces":         {delta(`{"content":"a"}`), delta(`{"content":""}`), delta(`{"content":null}`), delta(`{}`), delta(`{"content":"b"}`)},
		"thinking first":       {delta(`{"reasoning_content":"hm"}`), delta(`{"reasoning_content":"m"}`), delta(`{"content":"a"}`), delta(`{"content":"b"}`), delta(`{"content":"c"}`)},
		"thinking in between":  {delta(`{"content":"a"}`), delta(`{"content":"b"}`), delta(`{"reasoning_content":"hm"}`), delta(`{"content":"c"}`), delta(`{"content":"d"}`)},
		"both in one":          {delta(`{"content":"a"}`), delta(`{"content":"b","reasoning_content":"hm"}`), delta(`{"content":"c"}`)},
		"empty thinking":       {delta(`{"content":"a"}`), delta(`{"content":"b","reasoning_content":null,"tool_calls":null}`), delta(`{"content":"c"}`)},
		"a tool, then text":    {delta(`{"content":"a"}`), delta(`{"content":"b"}`), tool, delta(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`), delta(`{"content":"late"}`), delta(`{"content":"r"}`)},
		"parts":                {delta(`{"content":"a"}`), delta(`{"content":[{"type":"text","text":"b"}]}`), delta(`{"content":"c"}`)},
		"usage on every chunk": {delta(`{"content":"a"}`), `{"id":"x","choices":[{"index":0,"delta":{"content":"b"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`, delta(`{"content":"c"}`)},
		"text with the finish": {delta(`{"content":"a"}`), `{"id":"x","choices":[{"index":0,"delta":{"content":"b"},"finish_reason":"length"}]}`},
		"more than one choice": {delta(`{"content":"a"}`), `{"id":"x","choices":[{"index":0,"delta":{"content":"b"}},{"index":1,"delta":{"content":"z"}}]}`, delta(`{"content":"c"}`)},
		"a field twice":        {delta(`{"content":"a"}`), delta(`{"content":"b","content":"z"}`), delta(`{"content":"c"}`)},
		"an unknown field":     {delta(`{"content":"a"}`), delta(`{"content":"b","new":1}`), delta(`{"content":"c"}`)},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			events = append(events, end...)
			want, _ := run(t, events, false)
			got, quick := run(t, events, true)
			if !reflect.DeepEqual(got, want) {
				g, _ := json.Marshal(got)
				w, _ := json.Marshal(want)
				t.Errorf("got  %s\nwant %s", g, w)
			}
			if name == "text" && quick != 2 {
				t.Errorf("%d events took the short way, not 2", quick)
			}
		})
	}
}
