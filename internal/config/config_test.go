package config

import (
	"os"
	"strings"
	"testing"
)

func TestExampleIsValid(t *testing.T) {
	b, err := os.ReadFile("../../gateway.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b, func(string) string { return "set" }); err != nil {
		t.Fatal(err)
	}
}

func TestRefusals(t *testing.T) {
	base := `{"providers":[{"name":"p","endpoints":{"chat":"URL"},"keys":[{"label":"a","env":"K"}]}],
	"combos":[{"name":"c","steps":[{"provider":"p","model":"m"}]}],
	"agent_keys":[{"name":"me","hash":"` + strings.Repeat("a", 64) + `"EXTRA}]TOP}`
	get := func(url, extra, top string) error {
		j := strings.NewReplacer("URL", url, "EXTRA", extra, "TOP", top).Replace(base)
		_, err := Parse([]byte(j), func(k string) string { return "v" })
		return err
	}
	if err := get("https://x.test", "", ""); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"plain http":            get("http://x.test", "", ""),
		"budget without prices": get("https://x.test", `,"daily_budget_usd":1,"combos":["c"]`, ""),
		"budget without combos": get("https://x.test", `,"daily_budget_usd":1`, ""),
		"public admin":          get("https://x.test", "", `,"admin_listen":"0.0.0.0:1"`),
		"unknown field":         get("https://x.test", "", `,"api_key":"x"`),
	} {
		if err == nil {
			t.Error(name, "was accepted")
		}
	}
}
