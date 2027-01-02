// Package ledger records what each request used. It never stores prompts or answers.
package ledger

import (
	"context"
	"database/sql"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Entry is one request.
type Entry struct {
	At         time.Time
	AgentKey   string
	Combo      string
	Provider   string
	KeyLabel   string
	Model      string
	Client     string
	Upstream   string
	In         int64
	Out        int64
	CacheRead  int64
	CacheWrite int64
	CostUSD    float64
	Priced     bool
	Status     int
	TTFBms     int64
	TotalMs    int64
	Attempts   int
}

// Ledger is the SQLite store.
type Ledger struct {
	write                sync.Mutex
	addRequest, addDaily *sql.Stmt

	db *sql.DB
	mu sync.Mutex
	// spent caches today's cost per agent key, so budgets need no query per request.
	day   string
	spent map[string]float64
	now   func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS requests (
  id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, agent_key TEXT NOT NULL, combo TEXT NOT NULL,
  provider TEXT NOT NULL, key_label TEXT NOT NULL, model TEXT NOT NULL, client TEXT NOT NULL, upstream TEXT NOT NULL,
  tokens_in INTEGER NOT NULL, tokens_out INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
  cost_usd REAL NOT NULL, priced INTEGER NOT NULL, status INTEGER NOT NULL,
  ttfb_ms INTEGER NOT NULL, total_ms INTEGER NOT NULL, attempts INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS requests_ts ON requests(ts);
CREATE TABLE IF NOT EXISTS daily (
  day TEXT NOT NULL, agent_key TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
  requests INTEGER NOT NULL, errors INTEGER NOT NULL, tokens_in INTEGER NOT NULL, tokens_out INTEGER NOT NULL,
  cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, cost_usd REAL NOT NULL, unpriced INTEGER NOT NULL,
  PRIMARY KEY (day, agent_key, provider, model)
);
CREATE TABLE IF NOT EXISTS places (agent_key TEXT NOT NULL, country TEXT NOT NULL, since INTEGER NOT NULL, PRIMARY KEY (agent_key, country));
CREATE TABLE IF NOT EXISTS audit (id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, detail TEXT NOT NULL);`

const (
	insertRequest = `INSERT INTO requests (ts,agent_key,combo,provider,key_label,model,client,upstream,tokens_in,tokens_out,cache_read,cache_write,cost_usd,priced,status,ttfb_ms,total_ms,attempts) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	insertDaily   = `INSERT INTO daily VALUES (?,?,?,?,1,?,?,?,?,?,?,?)
		ON CONFLICT(day,agent_key,provider,model) DO UPDATE SET requests=requests+1, errors=errors+excluded.errors,
		tokens_in=tokens_in+excluded.tokens_in, tokens_out=tokens_out+excluded.tokens_out,
		cache_read=cache_read+excluded.cache_read, cache_write=cache_write+excluded.cache_write,
		cost_usd=cost_usd+excluded.cost_usd, unpriced=unpriced+excluded.unpriced`
)

// Open creates or opens the database. Days are counted in UTC.
func Open(path string) (*Ledger, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	l := &Ledger{db: db, spent: map[string]float64{}, now: time.Now}
	// Every request writes these two, so SQLite parses them once.
	if l.addRequest, err = db.Prepare(insertRequest); err == nil {
		l.addDaily, err = db.Prepare(insertDaily)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return l, nil
}

// Close closes the database.
func (l *Ledger) Close() error { return l.db.Close() }

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// Add stores one request and folds it into the day's totals in one transaction.
func (l *Ledger) Add(ctx context.Context, e Entry) error {
	if e.At.IsZero() {
		e.At = l.now()
	}
	// SQLite takes one writer at a time. Waiting here is quicker than its retry with sleeps.
	l.write.Lock()
	defer l.write.Unlock()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.StmtContext(ctx, l.addRequest).ExecContext(ctx,
		e.At.Unix(), e.AgentKey, e.Combo, e.Provider, e.KeyLabel, e.Model, e.Client, e.Upstream, e.In, e.Out, e.CacheRead, e.CacheWrite, e.CostUSD, e.Priced, e.Status, e.TTFBms, e.TotalMs, e.Attempts); err != nil {
		return err
	}
	failed, unpriced := 0, 0
	if e.Status >= 400 {
		failed = 1
	}
	if !e.Priced && e.In+e.Out > 0 {
		unpriced = 1
	}
	if _, err := tx.StmtContext(ctx, l.addDaily).ExecContext(ctx,
		day(e.At), e.AgentKey, e.Provider, e.Model, failed, e.In, e.Out, e.CacheRead, e.CacheWrite, e.CostUSD, unpriced); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.day == day(e.At) {
		if _, ok := l.spent[e.AgentKey]; ok {
			l.spent[e.AgentKey] += e.CostUSD
		}
	}
	return nil
}

// Spent returns what an agent key cost today.
func (l *Ledger) Spent(ctx context.Context, agentKey string) (float64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	today := day(l.now())
	if l.day != today {
		l.day, l.spent = today, map[string]float64{}
	}
	if v, ok := l.spent[agentKey]; ok {
		return v, nil
	}
	var v float64
	err := l.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_usd),0) FROM daily WHERE day=? AND agent_key=?`, today, agentKey).Scan(&v)
	if err == nil {
		l.spent[agentKey] = v
	}
	return v, err
}

// Day is one day's total for one agent key, provider and model.
type Day struct {
	Day        string  `json:"day"`
	AgentKey   string  `json:"agent_key"`
	Provider   string  `json:"provider"`
	Model      string  `json:"model"`
	Requests   int64   `json:"requests"`
	Errors     int64   `json:"errors"`
	In         int64   `json:"tokens_in"`
	Out        int64   `json:"tokens_out"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	CostUSD    float64 `json:"cost_usd"`
	Unpriced   int64   `json:"unpriced"`
}

// Days returns the totals of the last n days, today included.
func (l *Ledger) Days(ctx context.Context, n int) ([]Day, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT day,agent_key,provider,model,requests,errors,tokens_in,tokens_out,cache_read,cache_write,cost_usd,unpriced FROM daily WHERE day>=? ORDER BY day,agent_key,provider,model`,
		day(l.now().AddDate(0, 0, 1-n)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Day{}
	for rows.Next() {
		var d Day
		if err := rows.Scan(&d.Day, &d.AgentKey, &d.Provider, &d.Model, &d.Requests, &d.Errors, &d.In, &d.Out, &d.CacheRead, &d.CacheWrite, &d.CostUSD, &d.Unpriced); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Recent is one finished request: names, counts and times, never what was said.
type Recent struct {
	At       int64   `json:"at"`
	AgentKey string  `json:"agent_key"`
	Combo    string  `json:"combo"`
	Provider string  `json:"provider"`
	KeyLabel string  `json:"key"`
	Model    string  `json:"model"`
	Status   int     `json:"status"`
	In       int64   `json:"tokens_in"`
	Out      int64   `json:"tokens_out"`
	CostUSD  float64 `json:"cost_usd"`
	Priced   bool    `json:"priced"`
	TTFBms   int64   `json:"ttfb_ms"`
	TotalMs  int64   `json:"total_ms"`
	Attempts int     `json:"attempts"`
}

// Recent returns the last n requests, newest first.
func (l *Ledger) Recent(ctx context.Context, n int) ([]Recent, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT ts,agent_key,combo,provider,key_label,model,status,tokens_in,tokens_out,cost_usd,priced,ttfb_ms,total_ms,attempts FROM requests ORDER BY id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Recent{}
	for rows.Next() {
		var r Recent
		if err := rows.Scan(&r.At, &r.AgentKey, &r.Combo, &r.Provider, &r.KeyLabel, &r.Model, &r.Status, &r.In, &r.Out, &r.CostUSD, &r.Priced, &r.TTFBms, &r.TotalMs, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune drops single requests older than keepDays. Daily totals stay.
func (l *Ledger) Prune(ctx context.Context, keepDays int) error {
	_, err := l.db.ExecContext(ctx, `DELETE FROM requests WHERE ts<?`, l.now().AddDate(0, 0, -keepDays).Unix())
	return err
}

// Backup writes a consistent copy of the database. It holds no prompts and no keys.
func (l *Ledger) Backup(ctx context.Context, to string) error {
	_, err := l.db.ExecContext(ctx, `VACUUM INTO ?`, to)
	return err
}

// Place is a country that an agent key was used from.
type Place struct {
	Country string `json:"country"`
	Since   int64  `json:"since"`
}

// Places returns the countries of every agent key, the first one first. Keys are named by what
// the server calls them.
func (l *Ledger) Places(ctx context.Context) (map[string][]Place, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT agent_key, country, since FROM places ORDER BY since, country`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Place{}
	for rows.Next() {
		var key string
		var p Place
		if err := rows.Scan(&key, &p.Country, &p.Since); err != nil {
			return nil, err
		}
		out[key] = append(out[key], p)
	}
	return out, rows.Err()
}

// AddPlace keeps a country a key was used from for the first time.
func (l *Ledger) AddPlace(ctx context.Context, key string, p Place) error {
	l.write.Lock()
	defer l.write.Unlock()
	_, err := l.db.ExecContext(ctx, `INSERT OR IGNORE INTO places VALUES (?,?,?)`, key, p.Country, p.Since)
	return err
}

// Audit records a change from outside the machine.
func (l *Ledger) Audit(ctx context.Context, actor, action, detail string) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO audit (ts, actor, action, detail) VALUES (?,?,?,?)`, l.now().Unix(), actor, action, detail)
	return err
}
