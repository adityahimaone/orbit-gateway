// Package usage reads token counts out of provider answers and prices them.
package usage

import (
	"bytes"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// Tokens are normalised so that In never includes cached tokens.
type Tokens struct {
	In, Out, CacheRead, CacheWrite int64
}

// Cost estimates the price in USD. ok is false when the model has no price.
func Cost(m *config.Model, t Tokens) (usd float64, ok bool) {
	if m == nil || m.PriceIn == nil || m.PriceOut == nil {
		return 0, false
	}
	read, write := *m.PriceIn, *m.PriceIn
	if m.CacheRead != nil {
		read = *m.CacheRead
	}
	if m.CacheWrite != nil {
		write = *m.CacheWrite
	}
	return (float64(t.In)**m.PriceIn + float64(t.Out)**m.PriceOut +
		float64(t.CacheRead)*read + float64(t.CacheWrite)*write) / 1e6, true
}

// Body reads the usage of a complete (not streamed) answer.
func Body(f config.Format, b []byte) Tokens {
	var t Tokens
	add(f, gjson.GetBytes(b, "usage"), &t)
	return t
}

// Stream collects usage from the data lines of a server-sent event stream.
type Stream struct {
	Format config.Format
	Tokens Tokens
}

// Line looks at one line of the stream. Lines without usage are skipped cheaply.
func (s *Stream) Line(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) || !bytes.Contains(line, []byte(`"usage"`)) {
		return
	}
	data := bytes.TrimSpace(line[5:])
	for _, path := range []string{"usage", "message.usage", "response.usage"} {
		if u := gjson.GetBytes(data, path); u.IsObject() {
			add(s.Format, u, &s.Tokens)
		}
	}
}

// add merges one usage object. Later values win, and absent fields keep what was seen before,
// which is how Anthropic streams split input and output between two events.
func add(f config.Format, u gjson.Result, t *Tokens) {
	if !u.IsObject() {
		return
	}
	set := func(dst *int64, v gjson.Result) {
		if v.Exists() && v.Int() > 0 {
			*dst = v.Int()
		}
	}
	if f == config.Messages {
		set(&t.In, u.Get("input_tokens"))
		set(&t.Out, u.Get("output_tokens"))
		set(&t.CacheRead, u.Get("cache_read_input_tokens"))
		set(&t.CacheWrite, u.Get("cache_creation_input_tokens"))
		return
	}
	in, out, cached := u.Get("prompt_tokens"), u.Get("completion_tokens"), u.Get("prompt_tokens_details.cached_tokens")
	if f == config.Responses {
		in, out, cached = u.Get("input_tokens"), u.Get("output_tokens"), u.Get("input_tokens_details.cached_tokens")
	}
	if in.Int() > 0 {
		c := cached.Int()
		if c == 0 {
			c = u.Get("prompt_cache_hit_tokens").Int()
		}
		t.CacheRead, t.In = c, max(in.Int()-c, 0)
	}
	set(&t.Out, out)
}
