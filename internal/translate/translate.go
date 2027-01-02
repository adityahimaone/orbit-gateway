// Package translate converts requests and answers between wire formats.
//
// It is a thin wrapper over the translators of CLIProxyAPI (MIT), pinned in go.mod. When the
// client and the provider speak the same format nothing is translated.
package translate

import (
	"bytes"
	"context"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

var registry = builtin.Registry()

var formats = map[config.Format]sdk.Format{
	config.Chat:      sdk.FormatOpenAI,
	config.Messages:  sdk.FormatClaude,
	config.Responses: sdk.FormatOpenAIResponse,
}

// Request converts a client request into the provider's format.
func Request(client, upstream config.Format, model string, body []byte, stream bool) []byte {
	return registry.TranslateRequest(formats[client], formats[upstream], model, body, stream)
}

// Answer turns one provider answer into what the client expects.
type Answer struct {
	client, upstream config.Format
	model            string
	original, sent   []byte
	state            any
	// text is the number of the open text block, or -1. See fast.go.
	text int
}

// NewAnswer keeps the state that a streamed translation carries between events.
func NewAnswer(client, upstream config.Format, model string, original, sent []byte) *Answer {
	return &Answer{client: client, upstream: upstream, model: model, original: original, sent: sent, text: -1}
}

// Body converts a complete answer. It returns nil when the answer cannot be converted.
func (a *Answer) Body(ctx context.Context, body []byte) []byte {
	return registry.TranslateNonStream(ctx, formats[a.upstream], formats[a.client], a.model, a.original, a.sent, body, &a.state)
}

// Event converts one upstream data payload into complete frames for the client.
func (a *Answer) Event(ctx context.Context, data []byte) [][]byte {
	// Nearly every event of an answer is one more piece of text. It needs no translator: that one
	// builds a document for each.
	quick := a.client == config.Messages && a.upstream == config.Chat
	if quick && a.text >= 0 {
		if text, ok := plainText(data); ok {
			return [][]byte{textFrame(a.text, text)}
		}
	}
	line := append([]byte("data: "), data...)
	chunks := registry.TranslateStream(ctx, formats[a.upstream], formats[a.client], a.model, a.original, a.sent, line, &a.state)
	out := chunks[:0]
	for _, c := range chunks {
		if f := a.frame(c); f != nil {
			out = append(out, f)
		}
	}
	if quick {
		a.text = openText(out)
	}
	return out
}

// frame gives every chunk the event framing of the client format.
func (a *Answer) frame(c []byte) []byte {
	if len(bytes.TrimSpace(c)) == 0 {
		return nil
	}
	if a.client == config.Chat && !bytes.HasPrefix(c, []byte("data:")) {
		c = append([]byte("data: "), c...)
	}
	switch {
	case bytes.HasSuffix(c, []byte("\n\n")):
		return c
	case bytes.HasSuffix(c, []byte("\n")):
		return append(c, '\n')
	default:
		return append(c, '\n', '\n')
	}
}
