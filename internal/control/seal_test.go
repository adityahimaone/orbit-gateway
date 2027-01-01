package control

import (
	"crypto/ecdh"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// seal does what web/src/seal.ts does in the browser.
func seal(t *testing.T, public, provider, secret string, endpoints map[config.Format]string) string {
	t.Helper()
	raw, _ := b64.DecodeString(public)
	to, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	once, _ := ecdh.P256().GenerateKey(rand.Reader)
	shared, _ := once.ECDH(to)
	point := once.PublicKey().Bytes()
	g, err := aead(shared, point)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	rand.Read(nonce)
	out := append(append([]byte{}, point...), nonce...)
	return b64.EncodeToString(g.Seal(out, nonce, []byte(secret), sealContext(provider, endpoints)))
}

func TestProvidersAndKeysFromTheWeb(t *testing.T) {
	file, p, env := setup(t)
	c, err := config.Load(file, env)
	if err != nil {
		t.Fatal(err)
	}
	files := At(c.Database)
	if err := files.SealKey(); err != nil {
		t.Fatal(err)
	}
	public, print := files.PublicKey()
	if err := files.SealKey(); err != nil {
		t.Fatal(err)
	}
	if again, _ := files.PublicKey(); again != public || len(print) != 19 {
		t.Fatalf("the key changed, or the fingerprint is %q", print)
	}
	if st, _ := os.Stat(files.Seal); st.Mode().Perm() != 0o600 {
		t.Fatalf("seal.key is %v", st.Mode())
	}

	now := time.Unix(1_800_000_000, 0)
	at := now.Unix()
	accept := func(text string) (string, *config.Config) {
		at++
		text = fmt.Sprintf(`{"at":%d,%s}`, at, text)
		return Accept(file, env, Change{ID: 1, Text: text, Proof: p.sign(t, Challenge("GW", text), 5, origin)}, now)
	}
	web := map[config.Format]string{config.Chat: "https://api.web.example/v1"}
	filed := c.Providers[0].Endpoints
	newKey := seal(t, public, "web", "sk-web-secret", web)
	extra := seal(t, public, "p", "sk-extra-secret", filed)

	code, next := accept(fmt.Sprintf(`"providers":{
		"web":{"disabled":false,"endpoints":{"chat":"https://api.web.example/v1"},"keys":[{"label":"one","sealed":%q}]},
		"p":{"disabled":false,"keys":[{"label":"two","sealed":%q}]}},
		"combos":{"both":{"strategy":"fallback","steps":[{"provider":"web","model":"x"},{"provider":"p","model":"m"}]}}`, newKey, extra))
	if code != Applied {
		t.Fatalf("code %q", code)
	}
	if k := next.Provider("web").Keys; len(k) != 1 || k[0].Secret != "sk-web-secret" || !next.Provider("web").Web {
		t.Fatal("the web provider has no key")
	}
	if k := next.Provider("p").Keys; len(k) != 2 || k[0].Secret != "secret" || k[1].Secret != "sk-extra-secret" {
		t.Fatal("the extra key is not there")
	}
	stored, _ := os.ReadFile(files.Overrides)
	if strings.Contains(string(stored), "sk-web-secret") || strings.Contains(string(stored), "sk-extra-secret") {
		t.Fatal("a key is stored in the clear")
	}
	// A restart opens them again.
	if again, err := Load(file, env); err != nil || again.Provider("web").Keys[0].Secret != "sk-web-secret" {
		t.Fatal("not loaded again", err)
	}

	for name, text := range map[string]string{
		// The address is part of what was sealed, so a key can not be sent somewhere else.
		"moved key":         fmt.Sprintf(`"providers":{"web":{"disabled":false,"endpoints":{"chat":"https://evil.example/v1"},"keys":[{"label":"one","sealed":%q}]}}`, newKey),
		"other provider":    fmt.Sprintf(`"providers":{"else":{"disabled":false,"endpoints":{"chat":"https://api.web.example/v1"},"keys":[{"label":"one","sealed":%q}]}}`, newKey),
		"file provider":     fmt.Sprintf(`"providers":{"p":{"disabled":false,"endpoints":{"chat":"https://api.web.example/v1"},"keys":[{"label":"one","sealed":%q}]}}`, newKey),
		"label twice":       fmt.Sprintf(`"providers":{"p":{"disabled":false,"keys":[{"label":"k","sealed":%q}]}}`, extra),
		"plain http":        `"providers":{"h":{"disabled":false,"endpoints":{"chat":"http://127.0.0.1:1"},"keys":[{"label":"one","sealed":"AA"}]}}`,
		"no key":            `"providers":{"n":{"disabled":false,"endpoints":{"chat":"https://api.web.example"}}}`,
		"line break in key": fmt.Sprintf(`"providers":{"p":{"disabled":false,"keys":[{"label":"z","sealed":%q}]}}`, seal(t, public, "p", "a\r\nX: y", filed)),
		"plain key field":   `"providers":{"p":{"disabled":false,"keys":[{"label":"z","secret":"sk"}]}}`,
	} {
		if code, cfg := accept(text); code != Invalid || cfg != nil {
			t.Errorf("%s: %q", name, code)
		}
	}
}

// A key sealed by web/src/seal.ts of Orbit, with a private key made for this test only.
func TestOpensWhatTheBrowserSealed(t *testing.T) {
	files := At(t.TempDir() + "/g.db")
	if err := os.WriteFile(files.Seal, []byte("-Lg07fD8LDpqqkGAdiMjV2Hr_rCQU2yWenSYmm25-5w"), 0o600); err != nil {
		t.Fatal(err)
	}
	if public, print := files.PublicKey(); public != "BDba4FcraO27H1vsc7R64GR0b7KNjXRqV-riOMkoPSPhDzGwUa4NwskU8qjpHYvWX4eFkeQzwSXtpH6gzWPqi00" || print != "1EFF A814 62A9 C9B1" {
		t.Fatal("public key or fingerprint differ:", public, print)
	}
	private, err := files.private()
	if err != nil {
		t.Fatal(err)
	}
	endpoints := map[config.Format]string{config.Chat: "https://a.example/v1", config.Responses: "https://b.example/v1"}
	const sealed = "BKHNlndKhl_3Zv-ZPQb3Y5_uqA76FelM1EQBb5UrYv53HoFRnDap-ZpJsRmJvrQNgJyGiEIg-aL_7V8sqWYGCAwA3IgsTfVaktrFGTvEQsX830TamvxmRZQJLHZv8XzW6HHmNmLWxrntYI7f4Ol8nA"
	if got, err := open(private, sealed, sealContext("web", endpoints)); err != nil || got != "sk-from-the-browser" {
		t.Fatal("not opened:", err)
	}
}
