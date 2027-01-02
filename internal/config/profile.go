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

const (
	maxConfigFileBytes   = 1 << 20 // 1 MiB safety limit for config.json
	maxProfileNameLength = 128
)

// ErrProfileExists is returned when saving a new named profile would overwrite
// a different profile that already exists in config.json.
var ErrProfileExists = errors.New("profile already exists")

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

// ProfileSnapshot holds the live-managed rule and exit-node state written to a
// named profile on explicit save. Unrelated profile fields are preserved.
type ProfileSnapshot struct {
	PreserveHost, RewriteOrigin *bool
	HTTP                        []string
	TCP                         []string
	Expose                      []string
	ExposeTLS                   []string
	Proxy                       string // empty stores explicit "proxy": "" so default proxy stays disabled
	ProxyUser                   string
	ProxyPass                   string
	ExitNode                    string
}

// SaveProfileOptions configures SaveProfile.
type SaveProfileOptions struct {
	Path          string
	ActiveProfile string
	TargetProfile string // empty updates ActiveProfile
	Snapshot      ProfileSnapshot
}

// SaveProfileResult summarizes a completed profile save.
type SaveProfileResult struct {
	Profile string
	Created bool
}

// ValidateProfileName checks that a profile name is non-empty, has no leading
// or trailing whitespace or control characters, and is within length limits.
func ValidateProfileName(name string) error {
	if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
		return errors.New("profile name must not be empty or have leading/trailing whitespace")
	}
	if len(name) > maxProfileNameLength {
		return fmt.Errorf("profile name must not exceed %d bytes", maxProfileNameLength)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("profile name must not contain control characters")
		}
	}
	return nil
}

// ValidateProfile checks that a Profile's saved rule specs, ports, and proxy
// credentials satisfy CLI validation rules before writing to disk.
func ValidateProfile(p Profile) error {
	if p.Hostname != nil && strings.TrimSpace(*p.Hostname) == "" {
		return errors.New("invalid hostname: must not be empty")
	}
	if p.StateDir != nil && strings.TrimSpace(*p.StateDir) == "" {
		return errors.New("invalid state-dir: must not be empty")
	}
	if p.ExitNode != nil && *p.ExitNode != "" && strings.TrimSpace(*p.ExitNode) == "" {
		return errors.New("invalid exit-node: must not be whitespace-only")
	}

	var localAddrs []string
	addLocal := func(kind, addr string) error {
		for _, prev := range localAddrs {
			if ListenAddrsConflict(prev, addr) {
				return fmt.Errorf("listen address %s conflicts with another saved listener on %s", addr, prev)
			}
		}
		localAddrs = append(localAddrs, addr)
		return nil
	}

	if p.HTTP != nil {
		for _, spec := range *p.HTTP {
			fwd, err := ParseHTTPMapping(spec, DefaultHTTPListenAddr)
			if err != nil {
				return fmt.Errorf("invalid http %q: %w", spec, err)
			}
			if err := addLocal("http", fwd.ListenAddr); err != nil {
				return err
			}
		}
	}
	if p.TCP != nil {
		for _, spec := range *p.TCP {
			fwd, err := ParseTCPMapping(spec)
			if err != nil {
				return fmt.Errorf("invalid tcp %q: %w", spec, err)
			}
			if err := addLocal("tcp", fwd.ListenAddr); err != nil {
				return err
			}
		}
	}

	seenExpose := make(map[string]bool)
	if p.Expose != nil {
		for _, spec := range *p.Expose {
			exp, err := ParseExposeMapping(spec, false)
			if err != nil {
				return fmt.Errorf("invalid expose %q: %w", spec, err)
			}
			if seenExpose[exp.RemotePort] {
				return fmt.Errorf("duplicate tailnet expose port %s", exp.RemotePort)
			}
			seenExpose[exp.RemotePort] = true
		}
	}
	if p.ExposeTLS != nil {
		for _, spec := range *p.ExposeTLS {
			exp, err := ParseExposeMapping(spec, true)
			if err != nil {
				return fmt.Errorf("invalid expose-tls %q: %w", spec, err)
			}
			if seenExpose[exp.RemotePort] {
				return fmt.Errorf("duplicate tailnet expose port %s", exp.RemotePort)
			}
			seenExpose[exp.RemotePort] = true
		}
	}

	hasProxy := false
	if p.Proxy != nil && *p.Proxy != "" {
		if strings.TrimSpace(*p.Proxy) == "" {
			return errors.New("invalid proxy: must not be whitespace-only")
		}
		addr, _, err := NormalizeListenAddr(*p.Proxy)
		if err != nil {
			return fmt.Errorf("invalid proxy %q: %w", *p.Proxy, err)
		}
		if err := addLocal("proxy", addr); err != nil {
			return err
		}
		hasProxy = true
	}

	var user, pass string
	if p.ProxyUser != nil {
		user = *p.ProxyUser
	}
	if p.ProxyPass != nil {
		pass = *p.ProxyPass
	}
	if err := ValidateProxyAuth(user, pass, hasProxy); err != nil {
		return err
	}

	return nil
}

// ListProfileInfo reads the config file at path (if it exists) and returns its
// default profile name and sorted profile names without exposing secrets.
func ListProfileInfo(path string) (defaultName string, names []string, err error) {
	if path == "" {
		return "", nil, nil
	}
	cf, err := LoadConfigFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, nil
		}
		return "", nil, err
	}
	names = make([]string, 0, len(cf.Profiles))
	for k := range cf.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return cf.Default, names, nil
}

// SaveProfile snapshots running rules and exit-node selection into the active
// profile or a brand-new named profile, preserving unrelated settings, other
// profiles, and the default profile. It refuses to silently overwrite a
// different existing profile, validates the resulting JSON before writing, and
// replaces the file atomically via a private temp file in the same directory.
func SaveProfile(opts SaveProfileOptions) (SaveProfileResult, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return SaveProfileResult{}, errors.New("config persistence is disabled or unavailable")
	}

	targetName := opts.TargetProfile
	if targetName == "" {
		if opts.ActiveProfile == "" {
			return SaveProfileResult{}, errors.New("no active profile; specify a profile name to save")
		}
		targetName = opts.ActiveProfile
	}
	if err := ValidateProfileName(targetName); err != nil {
		return SaveProfileResult{}, err
	}

	var cf *ConfigFile
	loaded, err := LoadConfigFile(opts.Path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return SaveProfileResult{}, err
		}
		cf = &ConfigFile{
			Profiles: make(map[string]Profile),
		}
	} else {
		cf = loaded
		if cf.Profiles == nil {
			cf.Profiles = make(map[string]Profile)
		}
	}

	existing, exists := cf.Profiles[targetName]
	if exists && targetName != opts.ActiveProfile {
		return SaveProfileResult{}, fmt.Errorf("%w: %q", ErrProfileExists, targetName)
	}

	prof := existing
	if opts.Snapshot.PreserveHost != nil {
		prof.PreserveHost = opts.Snapshot.PreserveHost
	}
	if opts.Snapshot.RewriteOrigin != nil {
		prof.RewriteOrigin = opts.Snapshot.RewriteOrigin
	}
	if len(opts.Snapshot.HTTP) > 0 {
		cp := append([]string(nil), opts.Snapshot.HTTP...)
		prof.HTTP = &cp
	} else {
		prof.HTTP = nil
	}
	if len(opts.Snapshot.TCP) > 0 {
		cp := append([]string(nil), opts.Snapshot.TCP...)
		prof.TCP = &cp
	} else {
		prof.TCP = nil
	}
	if len(opts.Snapshot.Expose) > 0 {
		cp := append([]string(nil), opts.Snapshot.Expose...)
		prof.Expose = &cp
	} else {
		prof.Expose = nil
	}
	if len(opts.Snapshot.ExposeTLS) > 0 {
		cp := append([]string(nil), opts.Snapshot.ExposeTLS...)
		prof.ExposeTLS = &cp
	} else {
		prof.ExposeTLS = nil
	}

	// Always store an explicit proxy value ("" when disabled) so reloading in
	// headless mode does not re-enable the implicit default proxy.
	proxyVal := opts.Snapshot.Proxy
	prof.Proxy = &proxyVal
	if proxyVal != "" && (opts.Snapshot.ProxyUser != "" || opts.Snapshot.ProxyPass != "") {
		u := opts.Snapshot.ProxyUser
		pw := opts.Snapshot.ProxyPass
		prof.ProxyUser = &u
		prof.ProxyPass = &pw
	} else {
		prof.ProxyUser = nil
		prof.ProxyPass = nil
	}

	if exitVal := strings.TrimSpace(opts.Snapshot.ExitNode); exitVal != "" {
		prof.ExitNode = &exitVal
	} else {
		prof.ExitNode = nil
	}

	if err := ValidateProfile(prof); err != nil {
		return SaveProfileResult{}, fmt.Errorf("validate profile %q: %w", targetName, err)
	}

	cf.Profiles[targetName] = prof

	encoded, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return SaveProfileResult{}, fmt.Errorf("marshal config: %w", err)
	}
	encoded = append(encoded, '\n')
	if len(encoded) > maxConfigFileBytes {
		return SaveProfileResult{}, fmt.Errorf("config exceeds maximum size of %d bytes", maxConfigFileBytes)
	}
	if _, err := ParseConfigFile(encoded); err != nil {
		return SaveProfileResult{}, fmt.Errorf("validate encoded config: %w", err)
	}

	if err := writeFileAtomicallyPrivate(opts.Path, encoded); err != nil {
		return SaveProfileResult{}, err
	}

	return SaveProfileResult{
		Profile: targetName,
		Created: !exists,
	}, nil
}

func writeFileAtomicallyPrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".taildock-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}
	cleanup = false
	return nil
}
