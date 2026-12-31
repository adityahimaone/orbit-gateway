package compact

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func TestToolOutputOnly(t *testing.T) {
	long := strings.Repeat("same line\\n", 2000)
	body := []byte(`{"messages":[{"role":"user","content":"` + long + `"},{"role":"user","content":[{"type":"tool_result","content":"` + long + `"}]}]}`)
	out := ToolOutput(config.Messages, body)
	if len(gjson.GetBytes(out, "messages.0.content").String()) != len(gjson.GetBytes(body, "messages.0.content").String()) {
		t.Error("what the user typed was changed")
	}
	got := gjson.GetBytes(out, "messages.1.content.0.content").String()
	if !strings.Contains(got, "repeated 1999 more times") || len(got) > 200 {
		t.Error(got)
	}
	if huge := Text(strings.Repeat("abcdefgh", 20000)); len(huge) > maxLen+100 || Text("short") != "short" {
		t.Error("limits", len(huge))
	}
}
