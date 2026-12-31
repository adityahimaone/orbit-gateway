package connect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeKeepsSettingsAndUndoes(t *testing.T) {
	f := filepath.Join(t.TempDir(), "settings.json")
	original := `{"model":"x","env":{"KEEP":"1"}}`
	if err := os.WriteFile(f, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Claude(f, "https://g.test/v1", "k", []string{"A: 1", "B: 2"}); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(f)
	for _, want := range []string{`"KEEP": "1"`, `"ANTHROPIC_BASE_URL": "https://g.test"`, `A: 1\nB: 2`, `"model": "x"`} {
		if !strings.Contains(string(b), want) {
			t.Error("missing", want, string(b))
		}
	}
	if err := Undo(f); err != nil {
		t.Fatal(err)
	}
	if b, _ = os.ReadFile(f); string(b) != original {
		t.Error("not restored", string(b))
	}
}

func TestClaudeNewFileAndBadFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "settings.json")
	if err := Claude(f, "https://g.test", "k", nil); err != nil {
		t.Fatal(err)
	}
	if err := Undo(f); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Error("a file that did not exist must be gone again")
	}
	_ = os.WriteFile(f, []byte("{nope"), 0o600)
	if Claude(f, "https://g.test", "k", nil) == nil {
		t.Error("broken JSON was overwritten")
	}
}
