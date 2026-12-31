// Package balance asks providers that have a documented balance API how much is left.
package balance

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// Balance is what is left on one provider key.
type Balance struct {
	Provider  string  `json:"provider"`
	Key       string  `json:"key"`
	Currency  string  `json:"currency"`
	Remaining float64 `json:"remaining"`
}

// A redirect would carry the key elsewhere.
var client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Fetch asks every enabled provider that names a balance API. One that does not answer is left
// out, so that an old number is never shown as current.
func Fetch(ctx context.Context, c *config.Config) []Balance {
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := []Balance{}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Balance == "" || p.Disabled {
			continue
		}
		url := p.BalanceURL
		if url == "" {
			url = config.BalanceURLs[p.Balance]
		}
		for _, k := range p.Keys {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				if err != nil {
					return
				}
				req.Header.Set("Authorization", "Bearer "+k.Secret)
				res, err := client.Do(req)
				if err != nil {
					return
				}
				defer res.Body.Close()
				b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
				if err != nil || res.StatusCode != 200 {
					return
				}
				found := Parse(p.Balance, b)
				mu.Lock()
				defer mu.Unlock()
				for _, f := range found {
					out = append(out, Balance{p.Name, k.Label, f.Currency, f.Remaining})
				}
			}()
		}
	}
	wg.Wait()
	return out
}

// Parse reads an answer of the given kind.
func Parse(kind string, b []byte) []Balance {
	var out []Balance
	switch kind {
	case "deepseek":
		// {"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"1.00"}]}
		for _, i := range gjson.GetBytes(b, "balance_infos").Array() {
			v, err := strconv.ParseFloat(i.Get("total_balance").String(), 64)
			if cur := i.Get("currency").String(); err == nil && cur != "" {
				out = append(out, Balance{Currency: cur, Remaining: v})
			}
		}
	case "openrouter":
		// {"data":{"limit_remaining":74.5}}, null when the key has no limit.
		if v := gjson.GetBytes(b, "data.limit_remaining"); v.Type == gjson.Number {
			out = append(out, Balance{Currency: "USD", Remaining: v.Float()})
		}
	}
	return out
}
