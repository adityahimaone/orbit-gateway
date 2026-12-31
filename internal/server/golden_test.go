package server

// Each translated direction with a streamed tool call, which is what coding agents live on.
// The checks are on what a client reads: the tool's name, its id and arguments that are whole
// JSON once the pieces are put together.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func events(body string) []gjson.Result {
	var out []gjson.Result
	for _, l := range strings.Split(body, "\n") {
		if d, ok := strings.CutPrefix(l, "data:"); ok && gjson.Valid(strings.TrimSpace(d)) {
			out = append(out, gjson.Parse(strings.TrimSpace(d)))
		}
	}
	return out
}

func chatToolStream(w http.ResponseWriter, _ *http.Request, _ []byte) {
	sse(w,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":""}}]}}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}}]}}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		`data: [DONE]`)
}

func messagesToolStream(w http.ResponseWriter, _ *http.Request, _ []byte) {
	sse(w,
		"event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`,
		"event: content_block_start\ndata: "+`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}`,
		"event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		"event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
		"event: content_block_stop\ndata: "+`{"type":"content_block_stop","index":0}`,
		"event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		"event: message_stop\ndata: "+`{"type":"message_stop"}`)
}

const schema = `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`

var clientRequests = map[config.Format]struct{ path, body string }{
	config.Messages:  {"/v1/messages", `{"model":"main","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"read a.go"}],"tools":[{"name":"read_file","description":"d","input_schema":` + schema + `}]}`},
	config.Chat:      {"/v1/chat/completions", `{"model":"main","stream":true,"messages":[{"role":"user","content":"read a.go"}],"tools":[{"type":"function","function":{"name":"read_file","description":"d","parameters":` + schema + `}}]}`},
	config.Responses: {"/v1/responses", `{"model":"main","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"read a.go"}]}],"tools":[{"type":"function","name":"read_file","description":"d","parameters":` + schema + `}]}`},
}

// toolCall puts the streamed pieces back together the way a client of that format would.
func toolCall(f config.Format, body string) (name, id, args string, ended bool) {
	var b strings.Builder
	for _, e := range events(body) {
		switch f {
		case config.Chat:
			c := e.Get("choices.0.delta.tool_calls.0")
			name += c.Get("function.name").String()
			id += c.Get("id").String()
			b.WriteString(c.Get("function.arguments").String())
			ended = ended || e.Get("choices.0.finish_reason").String() == "tool_calls"
		case config.Messages:
			if e.Get("content_block.type").String() == "tool_use" {
				name, id = e.Get("content_block.name").String(), e.Get("content_block.id").String()
			}
			b.WriteString(e.Get("delta.partial_json").String())
			ended = ended || e.Get("type").String() == "message_stop"
		case config.Responses:
			if e.Get("type").String() == "response.output_item.done" && e.Get("item.type").String() == "function_call" {
				name, id = e.Get("item.name").String(), e.Get("item.call_id").String()
				b.Reset()
				b.WriteString(e.Get("item.arguments").String())
			}
			ended = ended || e.Get("type").String() == "response.completed"
		}
	}
	return name, id, b.String(), ended
}

func TestStreamedToolCallInEveryDirection(t *testing.T) {
	for _, d := range []struct{ client, provider config.Format }{
		{config.Messages, config.Chat}, {config.Responses, config.Chat},
		{config.Chat, config.Messages}, {config.Responses, config.Messages},
	} {
		t.Run(string(d.client)+" to "+string(d.provider), func(t *testing.T) {
			h := chatToolStream
			if d.provider == config.Messages {
				h = messagesToolStream
			}
			a, b := upstream(t, h), upstream(t, chatOK)
			g, s := gateway(t, a, b, func(c *config.Config) {
				c.Providers[0].Endpoints = map[config.Format]string{d.provider: a.URL}
			})
			req := clientRequests[d.client]
			code, body := call(t, g, req.path, req.body)
			if code != 200 {
				t.Fatalf("status %d: %s", code, body)
			}
			if sent := a.last.Load().(string); !strings.Contains(sent, "read_file") || !strings.Contains(sent, `"path"`) {
				t.Errorf("the provider did not get the tool: %s", sent)
			}
			name, id, args, ended := toolCall(d.client, body)
			if name != "read_file" || id == "" || gjson.Get(args, "path").String() != "a.go" || !ended {
				t.Errorf("name=%q id=%q args=%q ended=%v\n%s", name, id, args, ended, body)
			}
			got := days(t, s)
			if len(got) != 1 || got[0].In != 10 || got[0].Out != 5 {
				t.Errorf("usage = %+v", got)
			}
		})
	}
}
