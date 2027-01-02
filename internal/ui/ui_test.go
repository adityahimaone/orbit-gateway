//go:build !noui

package ui

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/control"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/server"
)

func page(t *testing.T) (http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "gateway.db")
	file := filepath.Join(dir, "gateway.json")
	cfg := `{"listen":"127.0.0.1:8787","database":` + strconv.Quote(db) + `,"providers":[{"name":"p","endpoints":{"chat":"https://api.example.com"},"keys":[{"label":"k","env":"K"}]}],"combos":[{"name":"c","steps":[{"provider":"p","model":"m"}]}]}`
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(string) string { return "sk-secret-value" }
	c, err := control.Load(file, getenv)
	if err != nil {
		t.Fatal(err)
	}
	l, err := ledger.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := server.New(c, l, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return Handler(Options{Server: s, Version: "test", Change: func(_ context.Context, text string) string {
		code, next := control.Local(file, getenv, text, time.Now())
		if next != nil {
			s.SetConfig(next)
		}
		return code
	}}), db
}

type call struct {
	method, path, body, cookie, host, origin, remote, kind string
}

func do(h http.Handler, c call) *httptest.ResponseRecorder {
	r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	r.Host, r.RemoteAddr = "127.0.0.1:8788", "127.0.0.1:55000"
	if c.host != "" {
		r.Host = c.host
	}
	if c.remote != "" {
		r.RemoteAddr = c.remote
	}
	if c.origin != "" {
		r.Header.Set("Origin", c.origin)
	}
	if c.method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	if c.kind != "" {
		r.Header.Set("Content-Type", c.kind)
	}
	if c.cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookie, Value: c.cookie})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	w := do(h, call{method: "POST", path: "/api/ui/login", body: `{"token":"` + token + `"}`})
	if w.Code != 200 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatal("the session cookie is readable or sent across sites")
	}
	return c.Value
}

func TestOffUntilATokenIsMade(t *testing.T) {
	h, db := page(t)
	for _, p := range []string{"/", "/api/m/gateway/list", "/api/ui/session"} {
		if w := do(h, call{method: "GET", path: p}); w.Code != 404 {
			t.Fatalf("%s while off: %d", p, w.Code)
		}
	}
	token, err := On(db)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(File(db)); strings.Contains(string(b), token) {
		t.Fatal("the token itself was stored")
	}
	if w := do(h, call{method: "GET", path: "/"}); w.Code != 200 {
		t.Fatalf("page: %d", w.Code)
	}
}

func TestOnlyThisMachineAndOnlyWithASession(t *testing.T) {
	h, db := page(t)
	token, _ := On(db)
	id := login(t, h, token)
	for name, c := range map[string]struct {
		call call
		code int
	}{
		"no session":        {call{method: "GET", path: "/api/m/gateway/list"}, 401},
		"made up session":   {call{method: "GET", path: "/api/m/gateway/list", cookie: "x"}, 401},
		"another machine":   {call{method: "GET", path: "/api/m/gateway/list", cookie: id, remote: "10.0.0.9:1"}, 403},
		"a borrowed name":   {call{method: "GET", path: "/api/m/gateway/list", cookie: id, host: "evil.example.com:8788"}, 403},
		"another page":      {call{method: "POST", path: "/api/m/gateway/change", cookie: id, origin: "https://evil.example.com", body: `{}`}, 403},
		"a form post":       {call{method: "POST", path: "/api/m/gateway/change", cookie: id, kind: "text/plain", body: `{}`}, 403},
		"the tunnel's name": {call{method: "GET", path: "/api/m/gateway/list", cookie: id, host: "localhost:9000"}, 200},
	} {
		if w := do(h, c.call); w.Code != c.code {
			t.Errorf("%s: %d, want %d", name, w.Code, c.code)
		}
	}
	// A new token ends the sessions of the old one.
	if _, err := On(db); err != nil {
		t.Fatal(err)
	}
	if w := do(h, call{method: "GET", path: "/api/m/gateway/list", cookie: id}); w.Code != 401 {
		t.Fatalf("old session: %d", w.Code)
	}
}

func TestWrongTokensAreSlowedDown(t *testing.T) {
	h, db := page(t)
	token, _ := On(db)
	for range attempts {
		if w := do(h, call{method: "POST", path: "/api/ui/login", body: `{"token":"no"}`}); w.Code != 401 {
			t.Fatalf("wrong token: %d", w.Code)
		}
	}
	if w := do(h, call{method: "POST", path: "/api/ui/login", body: `{"token":"` + token + `"}`}); w.Code != 429 {
		t.Fatalf("after %d wrong ones: %d", attempts, w.Code)
	}
}

func TestReadsAndChangesWithoutShowingAKey(t *testing.T) {
	h, db := page(t)
	token, _ := On(db)
	id := login(t, h, token)
	read := func() (out struct {
		Snapshot struct {
			GatewayID string                  `json:"gateway_id"`
			Combos    []struct{ Name string } `json:"combos"`
			Cooling   []any                   `json:"cooling"`
			Overrides control.Overrides       `json:"overrides"`
		} `json:"snapshot"`
	}) {
		w := do(h, call{method: "GET", path: "/api/m/gateway/list", cookie: id})
		if w.Code != 200 || strings.Contains(w.Body.String(), "sk-secret-value") {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Snapshot.Cooling == nil {
			t.Fatal("cooling is null, the page expects a list")
		}
		return out
	}
	if s := read().Snapshot; s.GatewayID != localID || len(s.Combos) != 1 {
		t.Fatalf("snapshot: %+v", s)
	}
	text := `{"at":` + strconv.FormatInt(time.Now().Unix(), 10) + `,"combos":{"new":{"strategy":"fallback","steps":[{"provider":"p","model":"m"}]}}}`
	body, _ := json.Marshal(map[string]string{"gateway_id": localID, "text": text})
	change := call{method: "POST", path: "/api/m/gateway/change", cookie: id, body: string(body), origin: "http://127.0.0.1:8788"}
	if w := do(h, change); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if s := read().Snapshot; len(s.Combos) != 2 {
		t.Fatalf("the combo was not applied: %+v", s)
	}
	// The same change again is not newer than what is there.
	if w := do(h, change); w.Code != 400 {
		t.Fatalf("replay: %d", w.Code)
	}
}

// The page tests a provider like Orbit does: it asks, then reads the result when it is there.
func TestCheckNeedsSignInAndAKnownProvider(t *testing.T) {
	h, db := page(t)
	if r := do(h, call{method: "POST", path: "/api/m/gateway/check", body: `{"provider":"p"}`}); r.Code == 200 {
		t.Fatal("off or signed out means no")
	}
	token, err := On(db)
	if err != nil {
		t.Fatal(err)
	}
	if r := do(h, call{method: "POST", path: "/api/m/gateway/check", body: `{"provider":"p"}`}); r.Code != 401 {
		t.Fatal(r.Code)
	}
	in := do(h, call{method: "POST", path: "/api/ui/login", body: `{"token":"` + token + `"}`})
	id := in.Result().Cookies()[0].Value
	if r := do(h, call{method: "POST", path: "/api/m/gateway/check", body: `{"provider":"nope"}`, cookie: id}); r.Code != 400 {
		t.Fatal(r.Code)
	}
	if r := do(h, call{method: "GET", path: "/api/m/gateway/check/p", cookie: id}); r.Code != 200 || strings.TrimSpace(r.Body.String()) != `{"result":null}` {
		t.Fatal(r.Code, r.Body.String())
	}
}
