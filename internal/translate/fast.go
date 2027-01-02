package translate

import (
	"bytes"
	"strconv"

	"github.com/tidwall/gjson"
)

const textDelta = `{"type":"content_block_delta","index":`

// openText returns the number of the text block that is open after these frames, or -1 when the
// last thing the translator sent is not a piece of text.
func openText(frames [][]byte) int {
	if len(frames) == 0 {
		return -1
	}
	_, data, ok := bytes.Cut(frames[len(frames)-1], []byte("data:"))
	if !ok {
		return -1
	}
	r := gjson.ParseBytes(data)
	if r.Get("type").Str != "content_block_delta" || r.Get("delta.type").Str != "text_delta" {
		return -1
	}
	return int(r.Get("index").Int())
}

// plainText returns the JSON string of a chat chunk that carries one piece of text and nothing
// else. Anything it does not know is left to the translator.
func plainText(data []byte) (string, bool) {
	if !gjson.ValidBytes(data) {
		return "", false
	}
	text, plain := "", true
	gjson.ParseBytes(data).ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "id", "object", "created", "model", "system_fingerprint", "service_tier", "provider":
		case "choices":
			n := 0
			v.ForEach(func(_, choice gjson.Result) bool {
				n++
				text, plain = choiceText(choice)
				return plain && n == 1
			})
			plain = plain && n == 1
		default:
			plain = v.Type == gjson.Null
		}
		return plain
	})
	return text, plain && len(text) > 2
}

func choiceText(choice gjson.Result) (text string, plain bool) {
	plain = true
	choice.ForEach(func(k, v gjson.Result) bool {
		switch {
		case k.Str == "index":
			plain = v.Int() == 0
		case k.Str == "delta" && v.IsObject():
			v.ForEach(func(k, v gjson.Result) bool {
				switch {
				case k.Str == "content" && v.Type == gjson.String && text == "":
					text = v.Raw
				case k.Str == "role":
				default:
					plain = v.Type == gjson.Null
				}
				return plain
			})
		default:
			plain = v.Type == gjson.Null
		}
		return plain
	})
	return text, plain
}

// textFrame is the same frame the translator makes for a piece of text.
func textFrame(index int, text string) []byte {
	b := make([]byte, 0, len(text)+128)
	b = append(b, "event: content_block_delta\ndata: "+textDelta...)
	b = strconv.AppendInt(b, int64(index), 10)
	b = append(b, `,"delta":{"type":"text_delta","text":`...)
	b = append(b, text...)
	return append(b, "}}\n\n"...)
}
