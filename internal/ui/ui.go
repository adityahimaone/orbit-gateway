//go:build !noui

package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/balance"
	"github.com/adityahimaone/orbit-gateway/internal/control"
	"github.com/adityahimaone/orbit-gateway/internal/push"
	"github.com/adityahimaone/orbit-gateway/internal/server"
)

// The built page, every file gzipped. scripts/ui.sh makes it from the web app of Orbit.
//
//go:embed all:dist
var dist embed.FS

const (
	cookie   = "ogw_ui"
	lasts    = 12 * time.Hour
	attempts = 10 // wrong tokens a minute
	maxBody  = 192 << 10
	// localID stands where the gateway id of a passkey-signed change stands.
	localID = "local"
)

// Options is what the page needs of the running gateway.
type Options struct {
	Server  *server.Server
	Version string
	// Change applies settings the owner sent, and returns a result code of the control package.
	Change func(ctx context.Context, text string) string
}

type session struct {
	token string // the hash it was signed in with: a new token ends it
	until time.Time
}

type handler struct {
	Options
	mu       sync.Mutex
	sessions map[string]session
	failed   []time.Time

	balanceMu sync.Mutex
	balances  []balance.Balance
	balanceAt time.Time

	checkMu sync.Mutex
	checks  map[string]*server.Checked // the last test of each provider; nil while one runs
}

// Handler serves the page and its API, on a loopback address only.
func Handler(o Options) http.Handler {
	h := &handler{Options: o, sessions: map[string]session{}, checks: map[string]*server.Checked{}}
	m := http.NewServeMux()
	m.HandleFunc("GET /api/ui/session", h.signedIn(h.session))
	m.HandleFunc("POST /api/ui/login", h.login)
	m.HandleFunc("POST /api/ui/logout", h.logout)
	m.HandleFunc("GET /api/m/gateway/list", h.signedIn(h.list))
	m.HandleFunc("POST /api/m/gateway/change", h.signedIn(h.change))
	m.HandleFunc("POST /api/m/gateway/check", h.signedIn(h.check))
	m.HandleFunc("GET /api/m/gateway/check/{provider}", h.signedIn(h.checked))
	m.HandleFunc("GET /api/events", h.signedIn(h.events))
	missing := func(w http.ResponseWriter, _ *http.Request) { fail(w, 404, "not_found") }
	m.HandleFunc("GET /api/", missing)
	m.HandleFunc("POST /api/", missing)
	m.HandleFunc("GET /", h.file)
	return h.guard(m)
}

// guard lets only this machine in, by an address of this machine, from this page.
func (h *handler) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Off means not there at all.
		if wanted(h.Server.Config().Database) == "" {
			http.NotFound(w, r)
			return
		}
		// The Host check stops a web page whose name was pointed at 127.0.0.1.
		if !loopback(r.RemoteAddr) || !loopback(r.Host) {
			fail(w, 403, "forbidden")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin := r.Header.Get("Origin")
			kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if (origin != "" && origin != "http://"+r.Host) || kind != "application/json" {
				fail(w, 403, "forbidden")
				return
			}
		}
		head := w.Header()
		head.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		head.Set("X-Content-Type-Options", "nosniff")
		head.Set("Referrer-Policy", "no-referrer")
		head.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = strings.Trim(address, "[]")
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (h *handler) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookie)
		if err == nil {
			h.mu.Lock()
			s, ok := h.sessions[c.Value]
			h.mu.Unlock()
			if ok && time.Now().Before(s.until) && s.token == wanted(h.Server.Config().Database) {
				next(w, r)
				return
			}
		}
		fail(w, 401, "unauthorized")
	}
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil {
		fail(w, 400, "invalid_input")
		return
	}
	now := time.Now()
	want := wanted(h.Server.Config().Database)
	h.mu.Lock()
	defer h.mu.Unlock()
	for len(h.failed) > 0 && now.Sub(h.failed[0]) > time.Minute {
		h.failed = h.failed[1:]
	}
	if len(h.failed) >= attempts {
		fail(w, 429, "rate_limited")
		return
	}
	if want == "" || subtle.ConstantTimeCompare([]byte(hash(strings.TrimSpace(in.Token))), []byte(want)) != 1 {
		h.failed = append(h.failed, now)
		h.audit(r.Context(), "ui.login_refused", "")
		fail(w, 401, "unauthorized")
		return
	}
	for id, s := range h.sessions {
		if now.After(s.until) {
			delete(h.sessions, id)
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		fail(w, 500, "internal")
		return
	}
	id := base64.RawURLEncoding.EncodeToString(b)
	h.sessions[id] = session{want, now.Add(lasts)}
	h.audit(r.Context(), "ui.login", "")
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(lasts.Seconds())})
	write(w, map[string]bool{"ok": true})
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookie); err == nil {
		h.mu.Lock()
		delete(h.sessions, c.Value)
		h.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookie, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	write(w, map[string]bool{"ok": true})
}

// session says where tools reach the gateway, which is not the address of this page.
func (h *handler) session(w http.ResponseWriter, _ *http.Request) {
	host, port, err := net.SplitHostPort(h.Server.Config().Listen)
	if err != nil || host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	write(w, map[string]string{"base": "http://" + net.JoinHostPort(host, port), "version": h.Version})
}

// balanceNow asks the providers at most every five minutes, however often the page reads.
func (h *handler) balanceNow(ctx context.Context) []balance.Balance {
	h.balanceMu.Lock()
	defer h.balanceMu.Unlock()
	if time.Since(h.balanceAt) > 5*time.Minute {
		h.balances, h.balanceAt = balance.Fetch(ctx, h.Server.Config()), time.Now()
	}
	return h.balances
}

// list answers in the shape the Gateway pages of Orbit read.
func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	report, err := push.BuildWith(r.Context(), h.Server, h.Version, h.balanceNow(r.Context()))
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	days, err := h.Server.Ledger.Days(r.Context(), 60)
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	// The page always changes on top of what was changed before.
	if report.Overrides == nil {
		report.Overrides = &control.Overrides{}
	}
	report.GatewayID = localID
	report.SealKey, _ = control.At(h.Server.Config().Database).PublicKey()
	var last any
	if at := report.Overrides.At; at > 0 {
		last = map[string]any{"id": 1, "at": at, "state": "applied", "error": "", "signed": at}
	}
	now := report.At
	write(w, map[string]any{
		"now": now, "source": map[string]any{"source": "gateway", "state": "live", "ok_at": now, "tried_at": now},
		"snapshot": report, "days": days, "control": map[string]any{"keys": []string{}, "last": last},
	})
}

func (h *handler) change(w http.ResponseWriter, r *http.Request) {
	var in struct {
		GatewayID string `json:"gateway_id"`
		Text      string `json:"text"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in) != nil || in.GatewayID != localID {
		fail(w, 400, "invalid_input")
		return
	}
	if code := h.Change(r.Context(), in.Text); code != control.Applied {
		fail(w, 400, "invalid_input")
		return
	}
	write(w, map[string]bool{"ok": true})
}

// check starts a test of a provider. The page asks for the result until it is there, as it does
// in Orbit.
func (h *handler) check(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil || h.Server.Config().Provider(in.Provider) == nil {
		fail(w, 400, "invalid_input")
		return
	}
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	if had, ok := h.checks[in.Provider]; !ok || had != nil {
		h.checks[in.Provider] = nil
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			found, err := h.Server.Check(ctx, in.Provider)
			h.checkMu.Lock()
			defer h.checkMu.Unlock()
			if err != nil {
				delete(h.checks, in.Provider)
				return
			}
			h.checks[in.Provider] = found
		}()
	}
	write(w, map[string]bool{"ok": true})
}

func (h *handler) checked(w http.ResponseWriter, r *http.Request) {
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	write(w, map[string]any{"result": h.checks[r.PathValue("provider")]})
}

// events tells the page when the settings changed.
func (h *handler) events(w http.ResponseWriter, _ *http.Request) {
	o, _ := control.At(h.Server.Config().Database).Read()
	write(w, map[string]any{"rev": o.At, "idle": int(lasts.Seconds()), "away": "off"})
}

func (h *handler) file(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	// Every page of the app is the same document.
	if !strings.HasPrefix(name, "assets/") {
		name = "index.html"
	}
	b, err := fs.ReadFile(dist, "dist/"+name+".gz")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Every browser takes gzip, and keeping one form keeps the binary small.
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
	_, _ = w.Write(b)
}

func (h *handler) audit(ctx context.Context, action, detail string) {
	if err := h.Server.Ledger.Audit(ctx, "local-ui", action, detail); err != nil {
		h.Server.Log.Error("audit write failed", "error", err.Error())
	}
}

func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}
