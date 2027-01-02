package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

const origin = "https://orbit.example.com"

type passkey struct{ key *ecdsa.PrivateKey }

// sign does what a browser and an authenticator do for a challenge.
func (p passkey) sign(t *testing.T, challenge []byte, flags byte, from string) Assertion {
	client := []byte(fmt.Sprintf(`{"type":"webauthn.get","challenge":%q,"origin":%q}`, b64.EncodeToString(challenge), from))
	site := sha256.Sum256([]byte("orbit.example.com"))
	data := append(append([]byte{}, site[:]...), flags, 0, 0, 0, 1)
	h := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, data...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return Assertion{ID: "one", ClientDataJSON: b64.EncodeToString(client), AuthenticatorData: b64.EncodeToString(data), Signature: b64.EncodeToString(sig)}
}

func setup(t *testing.T) (string, passkey, func(string) string) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	owner := Owner{ID: "GW", Origin: origin, Keys: []Passkey{{ID: "one", Kty: "EC", X: b64.EncodeToString(raw[1:33]), Y: b64.EncodeToString(raw[33:])}}}
	b, _ := json.Marshal(owner)
	if err := os.WriteFile(filepath.Join(dir, "owner.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "gateway.json")
	cfg := `{"database":` + fmt.Sprintf("%q", filepath.Join(dir, "g.db")) + `,
	 "providers":[{"name":"p","endpoints":{"chat":"https://api.example.com"},"keys":[{"label":"k","env":"K"}],"models":[{"name":"m","price_in":1,"price_out":1}]}],
	 "combos":[{"name":"main","steps":[{"provider":"p","model":"m"}]}],
	 "agent_keys":[{"name":"mac","hash":"` + strings.Repeat("0", 64) + `","combos":["main"]}]}`
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return file, passkey{key}, func(string) string { return "secret" }
}

func TestOnlyASignedNewChangeIsApplied(t *testing.T) {
	file, p, env := setup(t)
	now := time.Unix(1_800_000_000, 0)
	change := func(text string, flags byte, from, gateway string) Change {
		return Change{ID: 1, Text: text, Proof: p.sign(t, Challenge(gateway, text), flags, from)}
	}
	text := fmt.Sprintf(`{"at":%d,"agents":{"mac":{"disabled":true,"daily_budget_usd":2,"requests_per_minute":5}}}`, now.Unix())
	good := change(text, 5, origin, "GW")

	refused := map[string]Change{
		"not verified":  change(text, 1, origin, "GW"),
		"other site":    change(text, 5, "https://evil.example.com", "GW"),
		"other gateway": change(text, 5, origin, "OTHER"),
		"text swapped":  {ID: 1, Text: strings.Replace(text, "true", "false", 1), Proof: good.Proof},
	}
	for name, ch := range refused {
		if code, c := Accept(file, env, ch, now); code != BadProof || c != nil {
			t.Errorf("%s: %q", name, code)
		}
	}
	// Addresses and keys are not something Orbit can send.
	sneaky := fmt.Sprintf(`{"at":%d,"providers":{"p":{"disabled":false,"endpoints":{"chat":"https://evil.example.com"}}}}`, now.Unix())
	if code, _ := Accept(file, env, change(sneaky, 5, origin, "GW"), now); code != Invalid {
		t.Errorf("sneaky: %q", code)
	}
	bad := fmt.Sprintf(`{"at":%d,"combos":{"main":{"strategy":"fallback","steps":[{"provider":"nobody","model":"m"}]}}}`, now.Unix())
	if code, _ := Accept(file, env, change(bad, 5, origin, "GW"), now); code != Invalid {
		t.Errorf("unknown provider: %q", code)
	}

	code, c := Accept(file, env, good, now)
	if code != Applied || !c.AgentKeys[0].Disabled || c.AgentKeys[0].DailyBudgetUSD != 2 {
		t.Fatalf("%q", code)
	}
	if c, err := Load(file, env); err != nil || !c.AgentKeys[0].Disabled {
		t.Errorf("not kept: %v", err)
	}
	if code, _ := Accept(file, env, good, now); code != Expired {
		t.Errorf("replay: %q", code)
	}
	if code, _ := Accept(file, env, change(fmt.Sprintf(`{"at":%d}`, now.Unix()+10), 5, origin, "GW"), now.Add(2*time.Hour)); code != Expired {
		t.Errorf("old: %q", code)
	}
}

func TestKeysMadeInOrbit(t *testing.T) {
	file, p, env := setup(t)
	now := time.Unix(1_800_000_000, 0)
	accept := func(at int64, body string) (string, *config.Config) {
		text := fmt.Sprintf(`{"at":%d,%s}`, at, body)
		return Accept(file, env, Change{Text: text, Proof: p.sign(t, Challenge("GW", text), 5, origin)}, now)
	}
	hash := strings.Repeat("a", 64)
	code, c := accept(now.Unix(), `"keys":{"laptop":{"hash":"`+hash+`","combos":["main"]}},"agents":{"laptop":{"disabled":false,"daily_budget_usd":1,"requests_per_minute":0}}`)
	if code != Applied || len(c.AgentKeys) != 2 || c.AgentKeys[1].Hash != hash || c.AgentKeys[1].DailyBudgetUSD != 1 {
		t.Fatalf("%q", code)
	}
	// A name of the file can not be taken over, and a plain key is not a hash.
	if code, _ := accept(now.Unix()+1, `"keys":{"mac":{"hash":"`+hash+`"}}`); code != Invalid {
		t.Errorf("takeover: %q", code)
	}
	if code, _ := accept(now.Unix()+2, `"keys":{"x":{"hash":"ogw_secret"}}`); code != Invalid {
		t.Errorf("not a hash: %q", code)
	}
	// The end of a key is kept, never more of it.
	if code, _ := accept(now.Unix()+3, `"keys":{"x":{"hash":"`+hash+`","hint":"ogw_secret"}}`); code != Invalid {
		t.Errorf("long hint: %q", code)
	}
	if code, _ := accept(now.Unix()+4, `"keys":{"x":{"hash":"`+hash+`","hint":"c405","created_at":5}}`); code != Applied {
		t.Errorf("hint: %q", code)
	}
	// Revoking is leaving it out.
	if code, c := accept(now.Unix()+5, `"keys":{}`); code != Applied || len(c.AgentKeys) != 1 {
		t.Errorf("revoke: %q", code)
	}
}

func TestTokenSaverSwitch(t *testing.T) {
	file, p, env := setup(t)
	now := time.Unix(1_800_000_000, 0)
	accept := func(at int64, combo string) (string, *config.Config) {
		text := fmt.Sprintf(`{"at":%d,"combos":{"main":%s}}`, at, combo)
		return Accept(file, env, Change{Text: text, Proof: p.sign(t, Challenge("GW", text), 5, origin)}, now)
	}
	const steps = `"strategy":"fallback","steps":[{"provider":"p","model":"m"}]`
	if code, c := accept(now.Unix(), `{`+steps+`,"compact":true}`); code != Applied || !c.Combos[0].Compact {
		t.Fatalf("on: %q", code)
	}
	// Left out, the file decides again.
	if code, c := accept(now.Unix()+1, `{`+steps+`}`); code != Applied || c.Combos[0].Compact {
		t.Fatalf("left out: %q", code)
	}
}

func TestNoOwnerNoChange(t *testing.T) {
	file, p, env := setup(t)
	os.Remove(filepath.Join(filepath.Dir(file), "owner.json"))
	text := `{"at":1800000000}`
	if code, _ := Accept(file, env, Change{Text: text, Proof: p.sign(t, Challenge("GW", text), 5, origin)}, time.Unix(1_800_000_000, 0)); code != BadProof {
		t.Errorf("%q", code)
	}
}

func TestAWindowsPasskeyWorksAndAnUnknownOneIsLeftOut(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := key.PublicKey.Bytes()
	code := b64.EncodeToString([]byte(fmt.Sprintf(`{"origin":%q,"keys":[{"id":"odd","label":"old","kty":"EC","x":"AA","y":"AA"},{"id":"win","label":"pc","kty":"EC","x":%q,"y":%q}]}`,
		origin, b64.EncodeToString(raw[1:49]), b64.EncodeToString(raw[49:]))))
	o, err := ParseCode(code)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Keys) != 1 || o.Keys[0].ID != "win" || len(o.Skipped) != 1 || o.Skipped[0] != "old" {
		t.Fatalf("kept %v, left out %v", o.Keys, o.Skipped)
	}
	challenge := Challenge(o.ID, "text")
	client := []byte(fmt.Sprintf(`{"type":"webauthn.get","challenge":%q,"origin":%q}`, b64.EncodeToString(challenge), origin))
	site := sha256.Sum256([]byte("orbit.example.com"))
	data := append(append([]byte{}, site[:]...), 5, 0, 0, 0, 1)
	h := sha256.Sum256(client)
	digest := sha512.Sum384(append(append([]byte{}, data...), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, key, digest[:])
	a := Assertion{ID: "win", ClientDataJSON: b64.EncodeToString(client), AuthenticatorData: b64.EncodeToString(data), Signature: b64.EncodeToString(sig)}
	if err := o.verify(challenge, a); err != nil {
		t.Fatal("refused", err)
	}
	if o.verify(Challenge(o.ID, "other"), a) == nil {
		t.Fatal("another text passed")
	}
}
