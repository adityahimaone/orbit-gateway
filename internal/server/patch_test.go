package server

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestPatchSetsModelAndAsksForUsage(t *testing.T) {
	for _, body := range []string{
		`{"model":"main","stream":true}`,
		`{"messages":[{"role":"user","content":"a } model \" b"}],"model":"main"}  `,
		`{"stream_options":{"include_usage":false},"model":"main"}`,
		`{"stream_options":null,"model":"main","x":{"model":"inner"}}`,
		`{"x":{"model":"inner"},"model":"main"}`,
	} {
		original := []byte(body)
		got := patch(original, `a"b`, true)
		if !gjson.ValidBytes(got) || gjson.GetBytes(got, "model").String() != `a"b` {
			t.Fatalf("model of %s: %s", body, got)
		}
		if string(original) != body {
			t.Fatalf("the original changed: %s", original)
		}
		if !gjson.GetBytes(got, "stream_options.include_usage").Bool() {
			t.Fatalf("usage not asked for %s: %s", body, got)
		}
		if plain := patch(original, "m", false); gjson.GetBytes(plain, "stream_options").Raw != gjson.Get(body, "stream_options").Raw {
			t.Fatalf("stream_options touched: %s", plain)
		}
	}
}
