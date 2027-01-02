package server

// Requests that are longer than a model takes: about how long one is, and how providers say that
// it does not fit.

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// A picture or a file costs about this much, however many bytes it is sent as.
const mediaTokens = 1500

// tokens estimates the length of a request at four bytes a token, not counting the bytes of
// pictures and files.
func tokens(body []byte) int {
	n, media := len(body), 0
	if bytes.Contains(body, []byte("base64")) {
		for _, mark := range []string{";base64,", `"data":"`, `"data": "`} {
			for rest := body; ; {
				i := bytes.Index(rest, []byte(mark))
				if i < 0 {
					break
				}
				rest = rest[i+len(mark):]
				end := bytes.IndexByte(rest, '"')
				// A data URL may itself be in a "data" field, and is counted by its own mark.
				if end > 4*mediaTokens && !bytes.HasPrefix(rest, []byte("data:")) {
					n -= end
					media++
				}
				if end < 0 {
					break
				}
				rest = rest[end:]
			}
		}
	}
	return max(n, 0)/4 + media*mediaTokens
}

// What providers write when a request is too long. Most send 400 with only this to tell it by.
var longWords = []string{"context_length_exceeded", "context length", "context window", "prompt is too long", "input is too long",
	"too many tokens", "reduce the length", "input token count", "maximum number of tokens", "exceeds the maximum number of input tokens"}

func tooLong(status int, body []byte) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != 0 && status != 400 && status != 422 {
		return false
	}
	// Only the error itself: a provider may repeat the prompt next to it.
	e := gjson.GetBytes(body, "error")
	text := strings.ToLower(e.Get("code").String() + " " + e.Get("type").String() + " " + e.Get("message").String())
	if !e.IsObject() {
		text = strings.ToLower(e.String() + " " + gjson.GetBytes(body, "message").String() + " " + gjson.GetBytes(body, "detail").String())
	}
	for _, w := range longWords {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// writeTooLong says it in the words that tools look for before they shorten a conversation.
func writeTooLong(w http.ResponseWriter, f config.Format, msg string) {
	if msg == "" {
		msg = "the request is longer than every model of this combo takes"
	}
	if f == config.Messages && !strings.Contains(msg, "prompt is too long") {
		msg = "prompt is too long: " + msg
	}
	b := errorBody(f, "invalid_request_error", msg)
	if f != config.Messages {
		b["error"].(map[string]any)["code"] = "context_length_exceeded"
	}
	writeJSON(w, 400, b)
}

// ended tells the state how a request to a combo of the config went. A provider/model name is
// whatever a client typed, so it raises nothing.
func (s *Server) ended(c *config.Config, combo string, ok bool) {
	for i := range c.Combos {
		if c.Combos[i].Name == combo {
			s.State.Ended(combo, ok)
			return
		}
	}
}
