package control

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/adityahimaone/orbit-gateway/internal/config"
)

// A provider key typed on the Gateway page is encrypted in the browser for this machine only.
// Orbit, its database and the overrides file hold the ciphertext; the private half stays in
// seal.key next to the database.
//
// The sealed form is base64url of: ephemeral P-256 point (65 bytes), nonce (12), AES-256-GCM
// output. The key comes from HKDF-SHA256 over the ECDH secret, salted with the ephemeral point.
// The provider name and addresses are authenticated with it, so a sealed key can not be moved
// to another address. web/src/seal.ts in Orbit builds the same.

const sealInfo = "orbit-gateway-key-1"

// SealKey makes the private key on first use. Only the service does this, so the file belongs
// to the user the service runs as.
func (f Files) SealKey() error {
	if _, err := os.Stat(f.Seal); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	return os.WriteFile(f.Seal, []byte(b64.EncodeToString(k.Bytes())), 0o600)
}

func (f Files) private() (*ecdh.PrivateKey, error) {
	b, err := os.ReadFile(f.Seal)
	if err != nil {
		return nil, err
	}
	raw, err := b64.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, errors.New(f.Seal + " can not be read")
	}
	return ecdh.P256().NewPrivateKey(raw)
}

// PublicKey is what the browser encrypts to, and a short fingerprint of it that the owner can
// compare with what the Gateway page shows. Both are empty before the service has run.
func (f Files) PublicKey() (public, fingerprint string) {
	k, err := f.private()
	if err != nil {
		return "", ""
	}
	p := k.PublicKey().Bytes()
	h := sha256.Sum256(p)
	return b64.EncodeToString(p), fmt.Sprintf("%X %X %X %X", h[:2], h[2:4], h[4:6], h[6:8])
}

// sealContext is the authenticated data of a sealed key.
func sealContext(provider string, endpoints map[config.Format]string) []byte {
	var b strings.Builder
	b.WriteString(sealInfo + "\n" + provider)
	for _, f := range slices.Sorted(maps.Keys(endpoints)) {
		b.WriteString("\n" + string(f) + " " + endpoints[f])
	}
	return []byte(b.String())
}

func aead(shared, salt []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, salt, sealInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// open returns the provider key. The error never says anything about the content.
func open(private *ecdh.PrivateKey, sealed string, context []byte) (string, error) {
	bad := errors.New("can not be opened on this machine")
	b, err := b64.DecodeString(sealed)
	if err != nil || len(b) < 65+12+16 {
		return "", bad
	}
	point, nonce, box := b[:65], b[65:77], b[77:]
	pub, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return "", bad
	}
	shared, err := private.ECDH(pub)
	if err != nil {
		return "", bad
	}
	g, err := aead(shared, point)
	if err != nil {
		return "", bad
	}
	plain, err := g.Open(nil, nonce, box, context)
	// A line break would end the header the key is sent in.
	if err != nil || len(bytes.TrimSpace(plain)) == 0 || bytes.ContainsAny(plain, "\r\n\x00") {
		return "", bad
	}
	return string(bytes.TrimSpace(plain)), nil
}
