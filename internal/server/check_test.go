package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/tidwall/gjson"
)

// listing is a provider with a list of models. With open, anyone may read it. first says whether
// the key is looked at before the model.
func listing(t *testing.T, open, first bool, good string, chat int) *fake {
	return upstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		ok := r.Header.Get("Authorization") == "Bearer "+good
		if strings.HasSuffix(r.URL.Path, "/models") {
			if !ok && !open {
				status(401, `{"error":{"message":"bad key `+good+`"}}`)(w, r, body)
				return
			}
			fmt.Fprint(w, `{"data":[
				{"id":"maker/big","context_length":200000,"top_provider":{"context_length":128000},"pricing":{"prompt":"0.00000028","completion":"0.00000042","input_cache_read":"0.00000003"}},
				{"id":"plain-4.5"},
				{"id":"auto","pricing":{"prompt":"-1","completion":"-1"}},
				{"id":"painter","architecture":{"output_modalities":["image"]}}]}`)
			return
		}
		bogus := gjson.GetBytes(body, "model").String() == noModel
		switch {
		case bogus && !first, bogus && ok:
			status(404, `{"error":{"message":"no such model"}}`)(w, r, body)
		case !ok:
			status(401, `{}`)(w, r, body)
		default:
			status(chat, `{"choices":[]}`)(w, r, body)
		}
	})
}

func TestCheckKeysAndModels(t *testing.T) {
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a key went to the public list")
		}
		fmt.Fprint(w, `{"data":[{"id":"x/plain-4-5","context_length":64000,"pricing":{"prompt":"0.000001","completion":"0.000002"}},{"id":"x/auto:free","pricing":{"prompt":"0","completion":"0"}}]}`)
	}))
	defer ref.Close()
	run := func(f *fake, edit func(*config.Config)) (*Server, *Checked) {
		_, s := gateway(t, f, upstream(t, chatOK), edit)
		s.referenceURL = ref.URL
		got, err := s.Check(context.Background(), "a")
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(got); strings.Contains(string(b), "secret-a") {
			t.Fatalf("a key leaked: %s", b)
		}
		return s, got
	}

	_, got := run(listing(t, false, true, "secret-a", 200), nil)
	if got.Keys[0].Result != KeyOK || !got.Listed || len(got.Models) != 3 {
		t.Fatalf("%+v", got)
	}
	big, guess := got.Models[1], got.Models[2]
	if big.Name != "maker/big" || *big.PriceIn != 0.28 || *big.PriceOut != 0.42 || *big.CacheRead != 0.03 || big.Context != 128000 || big.Reference {
		t.Fatalf("%+v", big)
	}
	if guess.Name != "plain-4.5" || *guess.PriceIn != 1 || guess.Context != 64000 || !guess.Reference {
		t.Fatalf("%+v", guess)
	}
	if got.Models[0].PriceIn != nil {
		t.Fatal("a price of -1 is no price")
	}

	s, got := run(listing(t, false, true, "another", 200), nil)
	if got.Keys[0].Result != KeyRejected || got.Listed {
		t.Fatalf("%+v", got)
	}
	if keys, _ := s.State.Needs(); len(keys) != 1 {
		t.Fatal("a rejected key needs the owner")
	}

	// A list that is open to anyone proves nothing by itself.
	for _, first := range []bool{true, false} {
		if _, got = run(listing(t, true, first, "another", 200), nil); got.Keys[0].Result != KeyRejected || !got.Listed {
			t.Fatalf("first=%v %+v", first, got)
		}
		if _, got = run(listing(t, true, first, "secret-a", 200), nil); got.Keys[0].Result != KeyOK {
			t.Fatalf("first=%v %+v", first, got)
		}
	}
	if _, got = run(listing(t, true, false, "secret-a", 402), nil); got.Keys[0].Result != KeyNoCredit {
		t.Fatalf("%+v", got)
	}

	// Topped up: the test ends the rest of a key that ran out.
	f := listing(t, false, true, "secret-a", 200)
	_, s = gateway(t, f, upstream(t, chatOK), nil)
	s.referenceURL = ""
	p := &s.Config().Providers[0]
	s.State.Refused(p, &p.Keys[0], 402)
	if _, err := s.Check(context.Background(), "a"); err != nil || len(s.State.Health()) != 0 || s.State.Broke("a", "k1") {
		t.Fatal("the key answers again", err, s.State.Health())
	}
	if _, err := s.Check(context.Background(), "nope"); err == nil {
		t.Fatal("unknown provider")
	}
}

func TestLongRequestMovesOn(t *testing.T) {
	const refusal = `{"error":{"message":"This model's maximum context length is 10 tokens.","type":"invalid_request_error"}}`
	a, b := upstream(t, status(400, refusal)), upstream(t, chatOK)
	h, s := gateway(t, a, b, nil)
	if code, body := call(t, h, "/v1/chat/completions", hi); code != 200 || !strings.Contains(body, "hello") {
		t.Fatal(code, body)
	}
	if len(s.State.Health()) != 0 {
		t.Fatal("the key did nothing wrong")
	}
	// It learned: the next one goes straight to b.
	before := a.calls.Load()
	call(t, h, "/v1/chat/completions", hi)
	if a.calls.Load() != before {
		t.Fatal("a step that is sure to fail was tried")
	}

	// Nobody takes it: the tool is told to shorten, in the words of its format.
	h, _ = gateway(t, upstream(t, status(400, refusal)), upstream(t, status(413, `{}`)), nil)
	if code, body := call(t, h, "/v1/messages", hi); code != 400 || !strings.Contains(body, "prompt is too long") {
		t.Fatal(code, body)
	}
	if code, body := call(t, h, "/v1/chat/completions", hi); code != 400 || !strings.Contains(body, "context_length_exceeded") {
		t.Fatal(code, body)
	}
}

func TestTokensIgnoreMediaBytes(t *testing.T) {
	pic := strings.Repeat("A", 400_000)
	for _, b := range []string{
		`{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pic + `"}}]}]}`,
		`{"messages":[{"content":[{"type":"image","source":{"type":"base64","data":"` + pic + `"}}]}]}`,
		`{"messages":[{"content":[{"type":"file","data":"data:application/pdf;base64,` + pic + `"}]}]}`,
	} {
		if n := tokens([]byte(b)); n < mediaTokens || n > mediaTokens+100 {
			t.Fatal(n)
		}
	}
	if n := tokens([]byte(strings.Repeat("word", 1000))); n != 1000 {
		t.Fatal(n)
	}
	if tooLong(400, []byte(`{"error":{"message":"bad field"},"input":"context window"}`)) {
		t.Fatal("only the error itself counts")
	}
}
