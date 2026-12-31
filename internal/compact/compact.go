// Package compact shortens tool output before it goes upstream. It is off unless a combo asks
// for it, because it changes what the model reads.
package compact

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

const (
	minLen = 4 << 10
	maxLen = 64 << 10
)

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// Text removes colour codes, folds repeated lines and cuts the middle out of huge output.
// The same input always gives the same output, so provider prompt caches still hit.
func Text(s string) string {
	if len(s) < minLen {
		return s
	}
	lines := strings.Split(ansi.ReplaceAllString(s, ""), "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		out = append(out, lines[i])
		if j-i > 2 {
			out = append(out, fmt.Sprintf("[previous line repeated %d more times]", j-i-1))
		} else {
			out = append(out, lines[i+1:j]...)
		}
		i = j
	}
	s = strings.Join(out, "\n")
	if len(s) > maxLen {
		head, tail := s[:maxLen*3/4], s[len(s)-maxLen/4:]
		s = strings.ToValidUTF8(head, "") + fmt.Sprintf("\n[%d bytes cut by the gateway]\n", len(s)-len(head)-len(tail)) + strings.ToValidUTF8(tail, "")
	}
	return s
}

// ToolOutput applies Text to the tool results of a request.
func ToolOutput(f config.Format, body []byte) []byte {
	edit := func(path string, v gjson.Result) {
		if v.Type != gjson.String {
			return
		}
		if short := Text(v.String()); short != v.String() {
			if b, err := sjson.SetBytes(body, path, short); err == nil {
				body = b
			}
		}
	}
	switch f {
	case config.Chat:
		for i, m := range gjson.GetBytes(body, "messages").Array() {
			if m.Get("role").String() == "tool" {
				edit(fmt.Sprintf("messages.%d.content", i), m.Get("content"))
			}
		}
	case config.Responses:
		for i, m := range gjson.GetBytes(body, "input").Array() {
			if m.Get("type").String() == "function_call_output" {
				edit(fmt.Sprintf("input.%d.output", i), m.Get("output"))
			}
		}
	case config.Messages:
		for i, m := range gjson.GetBytes(body, "messages").Array() {
			for j, part := range m.Get("content").Array() {
				if part.Get("type").String() != "tool_result" {
					continue
				}
				base := fmt.Sprintf("messages.%d.content.%d.content", i, j)
				content := part.Get("content")
				edit(base, content)
				if content.IsArray() {
					for k, c := range content.Array() {
						edit(fmt.Sprintf("%s.%d.text", base, k), c.Get("text"))
					}
				}
			}
		}
	}
	return body
}
