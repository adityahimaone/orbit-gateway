// Package connect points coding tools at the gateway, and puts them back.
package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const suffix = ".bak-orbit-gateway"

// Claude writes the gateway into Claude Code's settings.json and keeps the original once.
// headers holds extra "Name: value" lines, for example a Cloudflare Access service token.
func Claude(file, base, key string, headers []string) error {
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	settings := map[string]any{}
	if len(strings.TrimSpace(string(old))) > 0 {
		if err := json.Unmarshal(old, &settings); err != nil {
			return fmt.Errorf("%s is not valid JSON, so it was left alone", file)
		}
	}
	if err := backup(file, old); err != nil {
		return err
	}
	env, _ := settings["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	env["ANTHROPIC_BASE_URL"] = strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1")
	env["ANTHROPIC_AUTH_TOKEN"] = key
	if len(headers) > 0 {
		env["ANTHROPIC_CUSTOM_HEADERS"] = strings.Join(headers, "\n")
	}
	settings["env"] = env
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return write(file, append(b, '\n'))
}

// Undo restores the file as it was before the first connect. A file that did not exist is removed.
func Undo(file string) error {
	b, err := os.ReadFile(file + suffix)
	if err != nil {
		return fmt.Errorf("nothing to undo for %s", file)
	}
	if len(b) == 0 {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if err := write(file, b); err != nil {
		return err
	}
	return os.Remove(file + suffix)
}

func backup(file string, old []byte) error {
	if _, err := os.Stat(file + suffix); err == nil {
		return nil // the first backup is the real original
	}
	return write(file+suffix, old)
}

// write replaces the file in one step, readable only by the owner because it holds a key.
func write(file string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".orbit-gateway-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}

// Codex returns the config.toml lines for Codex. The file is not edited: TOML that was written
// by hand is safer changed by hand. The key and headers stay in environment variables.
func Codex(base, model string, access bool) string {
	base = strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1") + "/v1"
	s := fmt.Sprintf(`# Add to ~/.codex/config.toml, and put your gateway key in ORBIT_GATEWAY_KEY.
model = %q
model_provider = "orbit"

[model_providers.orbit]
name = "Orbit Gateway"
base_url = %q
env_key = "ORBIT_GATEWAY_KEY"
wire_api = "responses"
`, model, base)
	if access {
		s += `env_http_headers = { "CF-Access-Client-Id" = "CF_ACCESS_CLIENT_ID", "CF-Access-Client-Secret" = "CF_ACCESS_CLIENT_SECRET" }
`
	}
	return s
}

// OpenCode returns the provider block for opencode.json. The key stays in the environment.
func OpenCode(base, model string, access bool) string {
	options := map[string]any{"baseURL": strings.TrimRight(base, "/") + "/v1", "apiKey": "{env:ORBIT_GATEWAY_KEY}"}
	if access {
		options["headers"] = map[string]string{"CF-Access-Client-Id": "{env:CF_ACCESS_CLIENT_ID}", "CF-Access-Client-Secret": "{env:CF_ACCESS_CLIENT_SECRET}"}
	}
	b, _ := json.MarshalIndent(map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{"orbit": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "Orbit Gateway", "options": options,
			"models": map[string]any{model: map[string]any{}},
		}},
	}, "", "  ")
	return string(b) + "\n"
}
