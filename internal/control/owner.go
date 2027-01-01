// Package control applies changes that the owner makes on the Gateway page of Orbit. The owner
// allows it on this machine with "orbit-gateway manage", which keeps the public half of their
// passkeys here. Every change is signed by one of them over exactly the new settings, and this
// package checks that itself: a stolen session or a copy of Orbit's database changes nothing.
package control

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/url"
	"os"
	"strings"
)

// Owner says who may change the gateway from Orbit.
type Owner struct {
	// ID names this gateway, so that a signature is only good here.
	ID     string    `json:"id"`
	Origin string    `json:"origin"`
	Keys   []Passkey `json:"keys"`
	// Skipped names the passkeys in a code that can not sign for this gateway.
	Skipped []string `json:"-"`
}

// Passkey is the public half of a passkey, as a JSON Web Key.
type Passkey struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	Kty   string `json:"kty"`
	X     string `json:"x,omitempty"`
	Y     string `json:"y,omitempty"`
	N     string `json:"n,omitempty"`
	E     string `json:"e,omitempty"`
}

// Assertion is what a browser returns when the owner confirms with a passkey.
type Assertion struct {
	ID                string `json:"id"`
	ClientDataJSON    string `json:"client"`
	AuthenticatorData string `json:"data"`
	Signature         string `json:"signature"`
}

var b64 = base64.RawURLEncoding

var errProof = errors.New("proof")

// ParseCode reads what the Gateway page shows to paste after "orbit-gateway manage".
func ParseCode(code string) (Owner, error) {
	var o Owner
	b, err := b64.DecodeString(strings.TrimSpace(code))
	if err != nil || json.Unmarshal(b, &o) != nil {
		return o, errors.New("this is not a code from Orbit, copy it again")
	}
	o.ID = rand.Text()
	// A passkey of a kind that is not known here is left out, not a reason to refuse the others.
	read := o.Keys[:0]
	for _, k := range o.Keys {
		if _, err := k.public(); err != nil || k.ID == "" {
			o.Skipped = append(o.Skipped, k.Label)
			continue
		}
		read = append(read, k)
	}
	o.Keys = read
	return o, o.check()
}

func (o Owner) check() error {
	u, err := url.Parse(o.Origin)
	if err != nil || u.Hostname() == "" || o.Origin != u.Scheme+"://"+u.Host || (u.Scheme != "https" && u.Hostname() != "localhost") {
		return errors.New("the address of Orbit is not right")
	}
	if o.ID == "" || len(o.Keys) == 0 || len(o.Keys) > 20 {
		return errors.New("there is no passkey in it")
	}
	for _, k := range o.Keys {
		if _, err := k.public(); err != nil || k.ID == "" {
			return errors.New("a passkey in it can not be read")
		}
	}
	return nil
}

// ReadOwner reads the file. A missing one means that Orbit may change nothing.
func ReadOwner(file string) (Owner, error) {
	var o Owner
	st, err := os.Stat(file)
	if err != nil {
		return o, err
	}
	if st.Mode().Perm()&0o022 != 0 {
		return o, errors.New(file + " can be changed by other users: chmod go-w it")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return o, err
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return Owner{}, err
	}
	return o, o.check()
}

func (k Passkey) public() (crypto.PublicKey, error) {
	bad := errors.New("unknown kind of passkey")
	part := func(s string) []byte { b, _ := b64.DecodeString(s); return b }
	switch k.Kty {
	case "EC":
		// Orbit names no curve, so the size says which: P-256, or P-384 as Windows Hello may make.
		x, y := part(k.X), part(k.Y)
		curves := map[int]elliptic.Curve{32: elliptic.P256(), 48: elliptic.P384()}
		curve := curves[len(x)]
		if curve == nil || len(y) != len(x) {
			return nil, bad
		}
		return ecdsa.ParseUncompressedPublicKey(curve, append(append([]byte{4}, x...), y...))
	case "OKP":
		if x := part(k.X); len(x) == ed25519.PublicKeySize {
			return ed25519.PublicKey(x), nil
		}
	case "RSA":
		n, e := new(big.Int).SetBytes(part(k.N)), new(big.Int).SetBytes(part(k.E))
		if n.BitLen() >= 2048 && n.BitLen() <= 8192 && e.IsInt64() && e.Int64() > 2 && e.Int64() < 1<<31 {
			return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
		}
	}
	return nil, bad
}

// Challenge is what the passkey signs for a change. web/src/gateway.ts in Orbit builds the same.
func Challenge(gateway, text string) []byte {
	t := sha256.Sum256([]byte(text))
	h := sha256.Sum256([]byte("orbit-gateway-change-1\n" + gateway + "\n" + hexOf(t[:])))
	return h[:]
}

// verify checks a WebAuthn signature over the challenge: made by a known passkey, for this
// Orbit, with the owner present and recognised.
func (o Owner) verify(challenge []byte, a Assertion) error {
	i := -1
	for n, k := range o.Keys {
		if k.ID == a.ID {
			i = n
		}
	}
	client, err1 := b64.DecodeString(a.ClientDataJSON)
	data, err2 := b64.DecodeString(a.AuthenticatorData)
	sig, err3 := b64.DecodeString(a.Signature)
	if i < 0 || errors.Join(err1, err2, err3) != nil {
		return errProof
	}
	var c struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if json.Unmarshal(client, &c) != nil || c.Type != "webauthn.get" || c.Origin != o.Origin || c.CrossOrigin || c.Challenge != b64.EncodeToString(challenge) {
		return errProof
	}
	u, _ := url.Parse(o.Origin)
	site := sha256.Sum256([]byte(u.Hostname()))
	const present, verified = 1, 4
	if len(data) < 37 || !bytes.Equal(data[:32], site[:]) || data[32]&present == 0 || data[32]&verified == 0 {
		return errProof
	}
	key, err := o.Keys[i].public()
	if err != nil {
		return errProof
	}
	hash := sha256.Sum256(client)
	signed := append(bytes.Clone(data), hash[:]...)
	digest := sha256.Sum256(signed)
	good := false
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		// ES384 signs a SHA-384 digest.
		if k.Curve == elliptic.P384() {
			long := sha512.Sum384(signed)
			good = ecdsa.VerifyASN1(k, long[:], sig)
		} else {
			good = ecdsa.VerifyASN1(k, digest[:], sig)
		}
	case ed25519.PublicKey:
		good = ed25519.Verify(k, signed, sig)
	case *rsa.PublicKey:
		good = rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sig) == nil
	}
	if !good {
		return errProof
	}
	return nil
}
