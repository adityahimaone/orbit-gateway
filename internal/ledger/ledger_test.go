package ledger

import (
	"context"
	"path/filepath"
	"testing"
)

func TestRecentIsNewestFirstAndShort(t *testing.T) {
	l, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, m := range []string{"a", "b", "c"} {
		if err := l.Add(context.Background(), Entry{AgentKey: "mac", Model: m, Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := l.Recent(context.Background(), 2)
	if err != nil || len(got) != 2 || got[0].Model != "c" || got[1].Model != "b" {
		t.Fatal(got, err)
	}
}
