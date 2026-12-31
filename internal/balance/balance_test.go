package balance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

func TestFetch(t *testing.T) {
	answers := map[string]string{
		"/deepseek":   `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"12.50","granted_balance":"0","topped_up_balance":"12.50"}]}`,
		"/openrouter": `{"data":{"limit":100,"limit_remaining":74.5,"usage":25.5}}`,
		"/unlimited":  `{"data":{"limit":null,"limit_remaining":null,"usage":3}}`,
	}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(answers[r.URL.Path]))
	}))
	defer h.Close()
	for path, want := range map[string]float64{"/deepseek": 12.5, "/openrouter": 74.5, "/unlimited": -1, "/broken": -1} {
		kind := "openrouter"
		if path == "/deepseek" {
			kind = "deepseek"
		}
		got := Fetch(context.Background(), &config.Config{Providers: []config.Provider{{Name: "p", Balance: kind, BalanceURL: h.URL + path, Keys: []config.Key{{Label: "a", Secret: "k"}}}}})
		if want < 0 && len(got) != 0 || want >= 0 && (len(got) != 1 || got[0].Remaining != want || got[0].Currency != "USD") {
			t.Errorf("%s: %+v", path, got)
		}
	}
}
