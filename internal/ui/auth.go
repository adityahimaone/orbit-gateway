// Package ui serves the gateway's own web page: the same pages as the Gateway section of Orbit,
// on the machine of the gateway only. It is off until the owner makes a login token there.
package ui

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// File is where the hash of the login token is kept: next to the database.
func File(database string) string { return filepath.Join(filepath.Dir(database), "ui.token") }

// On makes a new login token, which switches the page on. Only its hash is kept.
func On(database string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := "ogwui_" + base64.RawURLEncoding.EncodeToString(b)
	file := File(database)
	// Written whole, then moved: the running gateway reads it on every request.
	if err := os.WriteFile(file+".tmp", []byte(hash(token)+"\n"), 0o600); err != nil {
		return "", err
	}
	return token, os.Rename(file+".tmp", file)
}

// Off switches the page off and ends every session.
func Off(database string) error {
	if err := os.Remove(File(database)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// wanted is the hash a token must have, empty while the page is off.
func wanted(database string) string {
	b, err := os.ReadFile(File(database))
	if err != nil {
		return ""
	}
	h := strings.TrimSpace(string(b))
	if d, err := hex.DecodeString(h); err != nil || len(d) != sha256.Size {
		return ""
	}
	return h
}

func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
