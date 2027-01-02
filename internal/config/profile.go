package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const maxConfigFileBytes = 1 << 20 // 1 MiB safety limit for config.json

// ConfigFile represents the strict JSON structure of taildock's config file:
//
//	{
//	  "default": "work",
//	  "profiles": {
//	    "work": {
//	      "private": true,
//	      "http": ["3774=http://peer:3773"],
//	      "proxy": "1055"
//	    }
//	  }
//	}
type ConfigFile struct {
	Default  string             `json:"default,omitempty"`
	Profiles map[string]Profile `json:"profiles"`
}

// Profile holds optional saved settings for a named preset. Pointer fields
// distinguish omitted keys from explicit false/empty values.
type Profile struct {
	Hostname      *string   `json:"hostname,omitempty"`
	StateDir      *string   `json:"state-dir,omitempty"`
	HTTP          *[]string `json:"http,omitempty"`
	TCP           *[]string `json:"tcp,omitempty"`
	Expose        *[]string `json:"expose,omitempty"`
	ExposeTLS     *[]string `json:"expose-tls,omitempty"`
	Proxy         *string   `json:"proxy,omitempty"`
	ProxyUser     *string   `json:"proxy-user,omitempty"`
	ProxyPass     *string   `json:"proxy-pass,omitempty"`
	ExitNode      *string   `json:"exit-node,omitempty"`
	RewriteOrigin *bool     `json:"rewrite-origin,omitempty"`
	PreserveHost  *bool     `json:"preserve-host,omitempty"`
	Private       *bool     `json:"private,omitempty"`
	Open          *bool     `json:"open,omitempty"`
	Verbose       *bool     `json:"verbose,omitempty"`
}

// DefaultConfigPath returns the per-user default config file path
// (%LOCALAPPDATA%\taildock\config.json on Windows, or
// <UserConfigDir>/taildock/config.json on Linux/macOS).
// It returns "" when no absolute user config directory is available,
// intentionally avoiding any current-working-directory fallback.
func DefaultConfigPath() string {
	return defaultConfigPath(os.Getenv, os.UserConfigDir)
}

func defaultConfigPath(getenv func(string) string, userConfigDir func() (string, error)) string {
	if runtime.GOOS == "windows" {
		if base := getenv("LOCALAPPDATA"); filepath.IsAbs(base) {
			return filepath.Join(base, "taildock", "config.json")
		}
	}
	base, err := userConfigDir()
	if err != nil || !filepath.IsAbs(base) {
		return ""
	}
	return filepath.Join(base, "taildock", "config.json")
}

// LoadConfigFile reads and strictly parses a JSON config file from disk.
func LoadConfigFile(path string) (*ConfigFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return nil, fmt.Errorf("config %s exceeds maximum size of %d bytes", path, maxConfigFileBytes)
	}

	cf, err := ParseConfigFile(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cf, nil
}

// ParseConfigFile strictly parses a taildock JSON config document.
// It enforces exact case-sensitive kebab-case keys, rejects unknown fields,
// duplicate keys, null values, and trailing tokens, and never echoes secret
// values in error messages.
func ParseConfigFile(data []byte) (*ConfigFile, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	rootFields, err := decodeStrictObject(data)
	if err != nil {
		return nil, err
	}

	cf := &ConfigFile{
		Profiles: make(map[string]Profile),
	}

	for key, raw := range rootFields {
		switch key {
		case "default":
			v, err := decodeStrictString(raw)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", key, err)
			}
			if v != "" && strings.TrimSpace(v) == "" {
				return nil, errors.New(`field "default": must not be whitespace-only`)
			}
			cf.Default = v

		case "profiles":
			rawProfiles, err := decodeStrictObject(raw)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", key, err)
			}
			for name, profRaw := range rawProfiles {
				if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
					return nil, fmt.Errorf("invalid profile name %q: must not be empty or have leading/trailing whitespace", name)
				}
				prof, err := decodeStrictProfile(name, profRaw)
				if err != nil {
					return nil, err
				}
				cf.Profiles[name] = prof
			}

		default:
			return nil, fmt.Errorf("unknown config field %q", key)
		}
	}

	if cf.Default != "" {
		if _, ok := cf.Profiles[cf.Default]; !ok {
			return nil, fmt.Errorf("default profile %q not found in profiles", cf.Default)
		}
	}

	return cf, nil
}

func decodeStrictProfile(name string, data []byte) (Profile, error) {
	fields, err := decodeStrictObject(data)
	if err != nil {
		return Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}

	var p Profile
	// Keep matching case-sensitive. encoding/json's struct decoder also
	// accepts case-insensitive matches and nulls for these optional fields.
	dest := map[string]any{
		"hostname": &p.Hostname, "state-dir": &p.StateDir,
		"http": &p.HTTP, "tcp": &p.TCP, "expose": &p.Expose, "expose-tls": &p.ExposeTLS,
		"proxy": &p.Proxy, "proxy-user": &p.ProxyUser, "proxy-pass": &p.ProxyPass,
		"exit-node": &p.ExitNode, "rewrite-origin": &p.RewriteOrigin,
		"preserve-host": &p.PreserveHost, "private": &p.Private, "open": &p.Open, "verbose": &p.Verbose,
	}
	for key, raw := range fields {
		switch field := dest[key].(type) {
		case **string:
			var v string
			v, err = decodeStrictString(raw)
			*field = &v
		case **bool:
			var v bool
			v, err = decodeStrictBool(raw)
			*field = &v
		case **[]string:
			var v []string
			v, err = decodeStrictStringSlice(raw)
			*field = &v
		default:
			return Profile{}, fmt.Errorf("profile %q: unknown field %q", name, key)
		}
		if err != nil {
			return Profile{}, fmt.Errorf("profile %q field %q: %w", name, key, err)
		}
	}

	return p, nil
}

func decodeStrictObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("expected JSON object: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}

	out := make(map[string]json.RawMessage)
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, errors.New("expected JSON object key string")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("field %q: invalid JSON value", key)
		}
		out[key] = raw
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected end of JSON object")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data after JSON object")
	}
	return out, nil
}

func decodeStrictString(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("expected string")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", errors.New("expected string")
	}
	return s, nil
}

func decodeStrictBool(raw []byte) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case bytes.Equal(trimmed, []byte("true")):
		return true, nil
	case bytes.Equal(trimmed, []byte("false")):
		return false, nil
	default:
		return false, errors.New("expected boolean")
	}
}

func decodeStrictStringSlice(raw []byte) ([]string, error) {
	var elems []*string
	if err := json.Unmarshal(raw, &elems); err != nil || elems == nil {
		return nil, errors.New("expected array of strings")
	}
	out := make([]string, len(elems))
	for i, elem := range elems {
		if elem == nil {
			return nil, errors.New("expected array of strings")
		}
		out[i] = *elem
	}
	return out, nil
}

func lookupProfile(cf *ConfigFile, name string) (Profile, error) {
	if cf != nil {
		if prof, ok := cf.Profiles[name]; ok {
			return prof, nil
		}
	}
	if cf == nil || len(cf.Profiles) == 0 {
		return Profile{}, fmt.Errorf("profile %q not found (no profiles defined)", name)
	}
	names := make([]string, 0, len(cf.Profiles))
	for k := range cf.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return Profile{}, fmt.Errorf("profile %q not found (available profiles: %s)", name, strings.Join(names, ", "))
}
