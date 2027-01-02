// Command orbit-gateway is a small AI model gateway: one address for every coding tool, with
// fallback between providers, budgets and a usage ledger.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
	"github.com/adityahimaone/orbit-gateway/internal/connect"
	"github.com/adityahimaone/orbit-gateway/internal/control"
	"github.com/adityahimaone/orbit-gateway/internal/ledger"
	"github.com/adityahimaone/orbit-gateway/internal/push"
	"github.com/adityahimaone/orbit-gateway/internal/server"
	"github.com/adityahimaone/orbit-gateway/internal/ui"
)

var version = "dev"

// pollEvery is how long a change signed in Orbit waits at most.
const pollEvery = 20 * time.Second

const help = `orbit-gateway <command>

  serve    [-config gateway.json]          run the gateway (SIGHUP reloads the config)
  check    [-config gateway.json]          validate the config and the key variables
  key new                                  make an agent key and its hash
  explain  [-config ...] -model NAME       show where a request would go
  stats    [-config ...]                   show the last 30 days
  connect  claude -url URL                 point Claude Code at the gateway (key in ORBIT_GATEWAY_KEY)
  connect  codex  -url URL -model NAME     print the Codex settings
  connect  opencode -url URL -model NAME   print the OpenCode settings
  undo     claude                          put Claude Code back
  test     [-config ...] -model NAME       try every provider of a model
  tail     [-config ...]                   watch requests as they finish
  backup   [-config ...] -out FILE         copy the usage database
  manage   CODE | off                      let the Gateway page of Orbit change settings
  ui       on | off                        the same pages on this machine, with a login token
  version
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "orbit-gateway:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(out, help)
		return nil
	}
	cmd, rest := args[0], args[1:]
	target := ""
	if (cmd == "key" || cmd == "connect" || cmd == "undo" || cmd == "manage" || cmd == "ui") && len(rest) > 0 {
		target, rest = rest[0], rest[1:]
	}
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	file := fl.String("config", "gateway.json", "config file")
	model := fl.String("model", "", "model or combo name")
	format := fl.String("format", "messages", "client format: chat, messages or responses")
	base := fl.String("url", "", "gateway address")
	to := fl.String("out", "", "backup file")
	if err := fl.Parse(rest); err != nil {
		return err
	}
	switch {
	case cmd == "version":
		fmt.Fprintln(out, version)
	case cmd == "serve":
		return serve(*file)
	case cmd == "check":
		c, err := control.Load(*file, os.Getenv)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "ok: %d providers, %d combos, %d agent keys\n", len(c.Providers), len(c.Combos), len(c.AgentKeys))
	case cmd == "key" && target == "new":
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		key := "ogw_" + base64.RawURLEncoding.EncodeToString(b)
		sum := sha256.Sum256([]byte(key))
		fmt.Fprintf(out, "key  (shown once, give it to the tool): %s\nhash (put it in the config):            %s\n", key, hex.EncodeToString(sum[:]))
	case cmd == "explain" || cmd == "stats":
		c, err := config.Load(*file, noSecrets)
		if err != nil {
			return err
		}
		u := "http://" + c.AdminListen + "/admin/stats"
		if cmd == "explain" {
			u = "http://" + c.AdminListen + "/admin/explain?" + url.Values{"model": {*model}, "format": {*format}}.Encode()
		}
		res, err := (&http.Client{Timeout: 5 * time.Second}).Get(u)
		if err != nil {
			return fmt.Errorf("the gateway is not running on %s", c.AdminListen)
		}
		defer res.Body.Close()
		_, err = io.Copy(out, res.Body)
		return err
	case cmd == "tail" || cmd == "test":
		c, err := config.Load(*file, noSecrets)
		if err != nil {
			return err
		}
		req, err := http.NewRequest(http.MethodGet, "http://"+c.AdminListen+"/admin/log", nil)
		if cmd == "test" {
			req, err = http.NewRequest(http.MethodPost, "http://"+c.AdminListen+"/admin/test?"+url.Values{"model": {*model}}.Encode(), nil)
		}
		if err != nil {
			return err
		}
		req.Header.Set("X-Orbit-Gateway", "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("the gateway is not running on %s", c.AdminListen)
		}
		defer res.Body.Close()
		_, err = io.Copy(out, res.Body)
		return err
	case cmd == "backup":
		c, err := config.Load(*file, noSecrets)
		if err != nil {
			return err
		}
		if *to == "" {
			return errors.New("needs -out")
		}
		l, err := ledger.Open(c.Database)
		if err != nil {
			return err
		}
		defer l.Close()
		if err := l.Backup(context.Background(), *to); err != nil {
			return err
		}
		return os.Chmod(*to, 0o600)
	case cmd == "ui" && (target == "on" || target == "off"):
		c, err := config.Load(*file, noSecrets)
		if err != nil {
			return err
		}
		if _, err := os.Stat(c.Database); err != nil {
			return fmt.Errorf("no database at %s: run this in the folder the gateway runs in", c.Database)
		}
		if target == "off" {
			if err := ui.Off(c.Database); err != nil {
				return err
			}
			fmt.Fprintln(out, "The local page is off.")
			return nil
		}
		token, err := ui.On(c.Database)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "The page is on at http://%s, on this machine only. From your computer, tunnel to it:\n  ssh -L 8788:%s user@this-machine   then open http://127.0.0.1:8788\nLogin token, shown once (run this again for a new one):\n  %s\n", c.AdminListen, c.AdminListen, token)
	case cmd == "manage":
		c, err := config.Load(*file, noSecrets)
		if err != nil {
			return err
		}
		files := control.At(c.Database)
		// The service reads owner.json next to its database, so a wrong folder would do nothing.
		if _, err := os.Stat(c.Database); err != nil {
			return fmt.Errorf("no database at %s: run this in the folder the gateway runs in", c.Database)
		}
		if target == "off" {
			if err := os.Remove(files.Owner); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			fmt.Fprintf(out, "Orbit can no longer change this gateway. What it changed stays until you delete %s and restart.\n", files.Overrides)
			return nil
		}
		o, err := control.ParseCode(target)
		if err != nil {
			return err
		}
		b, _ := json.MarshalIndent(o, "", "  ")
		if err := os.WriteFile(files.Owner, b, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "Orbit at %s may now change providers, provider keys, combos, budgets, switches and agent keys, signed by:\n", o.Origin)
		for _, k := range o.Keys {
			fmt.Fprintf(out, "  %s\n", k.Label)
		}
		for _, label := range o.Skipped {
			fmt.Fprintf(out, "Left out, a kind of passkey this gateway does not know: %s\n", label)
		}
		if _, print := files.PublicKey(); print != "" {
			fmt.Fprintf(out, "Gateway key fingerprint, as the Providers page shows it: %s\n", print)
		}
		fmt.Fprintln(out, "Restart the gateway to start listening. `orbit-gateway manage off` takes it back.")
	case (cmd == "connect" || cmd == "undo") && target == "claude":
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		settings := filepath.Join(home, ".claude", "settings.json")
		if cmd == "undo" {
			return connect.Undo(settings)
		}
		key := os.Getenv("ORBIT_GATEWAY_KEY")
		if *base == "" || key == "" {
			return errors.New("needs -url and ORBIT_GATEWAY_KEY")
		}
		var headers []string
		if id, secret := os.Getenv("CF_ACCESS_CLIENT_ID"), os.Getenv("CF_ACCESS_CLIENT_SECRET"); id != "" && secret != "" {
			headers = []string{"CF-Access-Client-Id: " + id, "CF-Access-Client-Secret: " + secret}
		}
		if err := connect.Claude(settings, *base, key, headers); err != nil {
			return err
		}
		fmt.Fprintln(out, "Claude Code now uses the gateway. `orbit-gateway undo claude` puts it back.")
	case cmd == "connect" && target == "opencode":
		if *base == "" || *model == "" {
			return errors.New("needs -url and -model")
		}
		fmt.Fprint(out, connect.OpenCode(*base, *model, os.Getenv("CF_ACCESS_CLIENT_ID") != ""))
	case cmd == "connect" && target == "codex":
		if *base == "" || *model == "" {
			return errors.New("needs -url and -model")
		}
		fmt.Fprint(out, connect.Codex(*base, *model, os.Getenv("CF_ACCESS_CLIENT_ID") != ""))
	default:
		fmt.Fprint(out, help)
		return errors.New("unknown command")
	}
	return nil
}

// noSecrets stands in for the environment where no key is used.
func noSecrets(string) string { return "unused" }

func serve(file string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	c, err := control.Load(file, os.Getenv)
	if err != nil {
		return err
	}
	l, err := ledger.Open(c.Database)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer l.Close()
	if err := control.At(c.Database).SealKey(); err != nil {
		return fmt.Errorf("key for sealed provider keys: %w", err)
	}
	s := server.New(c, l, log)

	// One change of the settings at a time: from Orbit, from the local page or from a reload.
	var settings sync.Mutex
	local := ui.Handler(ui.Options{Server: s, Version: version, Change: func(ctx context.Context, text string) string {
		settings.Lock()
		defer settings.Unlock()
		code, next := control.Local(file, os.Getenv, text, time.Now())
		action := "change.applied"
		if next != nil {
			s.SetConfig(next)
		} else {
			action = "change.refused"
		}
		log.Info(action, "from", "local-ui", "error", code)
		if err := l.Audit(ctx, "local-ui", action, fmt.Sprintf("%s %x", code, sha256.Sum256([]byte(text)))); err != nil {
			log.Error("audit write failed", "error", err.Error())
		}
		return code
	}})
	own := http.NewServeMux()
	own.Handle("/admin/", s.Admin())
	own.Handle("/", local)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// No write timeout: answers stream for minutes. The idle timer on the upstream bounds them.
	public := &http.Server{Addr: c.Listen, Handler: s.Public(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10, IdleTimeout: 2 * time.Minute}
	admin := &http.Server{Addr: c.AdminListen, Handler: own, ReadHeaderTimeout: 5 * time.Second}
	failed := make(chan error, 2)
	for _, h := range []*http.Server{public, admin} {
		go func() {
			if err := h.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		}()
	}
	log.Info("listening", "public", c.Listen, "admin", c.AdminListen)

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	prune := time.NewTicker(6 * time.Hour)
	defer prune.Stop()
	report := time.NewTicker(time.Duration(c.Orbit.IntervalSeconds) * time.Second)
	defer report.Stop()
	send := func() {
		o := s.Config().Orbit
		if o.URL == "" {
			return
		}
		r, err := push.Build(ctx, s, version)
		if err == nil {
			err = push.Send(ctx, o, r)
		}
		if err != nil && ctx.Err() == nil {
			log.Warn("push to orbit failed", "error", err.Error())
		}
	}
	go send()

	// Changes from Orbit are asked for every few seconds, so that a new key works almost at once, and only after `manage` allowed them here.
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	var done *push.Result
	var checking sync.Mutex
	apply := func() {
		cur := s.Config()
		owner, err := control.ReadOwner(control.At(cur.Database).Owner)
		if err != nil || cur.Orbit.URL == "" {
			return
		}
		asked, err := push.Poll(ctx, cur.Orbit, owner.ID, done)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("could not ask orbit for changes", "error", err.Error())
			}
			return
		}
		done = nil
		if asked.Check != "" && checking.TryLock() {
			go func() {
				defer checking.Unlock()
				found, err := s.Check(ctx, asked.Check)
				if err == nil {
					err = push.SendCheck(ctx, s.Config().Orbit, found)
				}
				if err != nil && ctx.Err() == nil {
					log.Warn("provider test failed", "provider", asked.Check, "error", err.Error())
				}
			}()
		}
		change := asked.Change
		if change == nil {
			return
		}
		settings.Lock()
		code, next := control.Accept(file, os.Getenv, *change, time.Now())
		done = &push.Result{ID: change.ID, Error: code}
		action := "change.applied"
		if next != nil {
			s.SetConfig(next)
		} else {
			action = "change.refused"
		}
		settings.Unlock()
		log.Info(action, "change", change.ID, "error", code)
		if err := l.Audit(ctx, "orbit", action, fmt.Sprintf("%d %s %x", change.ID, code, sha256.Sum256([]byte(change.Text)))); err != nil {
			log.Error("audit write failed", "error", err.Error())
		}
		if _, err := push.Poll(ctx, s.Config().Orbit, owner.ID, done); err == nil {
			done = nil
		}
		send()
	}

	var soon <-chan time.Time
	var told time.Time
	for {
		select {
		case <-ctx.Done():
			shut, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = admin.Shutdown(shut)
			return public.Shutdown(shut)
		case err := <-failed:
			return err
		case <-poll.C:
			apply()
		case <-hup:
			settings.Lock()
			next, err := control.Load(file, os.Getenv)
			if err == nil {
				s.SetConfig(next)
			}
			settings.Unlock()
			if err != nil {
				log.Error("reload refused, keeping the old config", "error", err.Error())
				continue
			}
			log.Info("config reloaded")
		case <-prune.C:
			if err := l.Prune(ctx, s.Config().KeepDays); err != nil {
				log.Warn("prune failed", "error", err.Error())
			}
		case <-report.C:
			go send()
		case <-s.State.Changed:
			// A rejected key or a combo that is down is worth a report of its own, one a minute.
			if soon == nil {
				soon = time.After(max(5*time.Second, time.Minute-time.Since(told)))
			}
		case <-soon:
			soon, told = nil, time.Now()
			go send()
		}
	}
}
