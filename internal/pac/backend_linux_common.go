package pac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	gnomeProxySchema  = "org.gnome.system.proxy"
	gnomeKeyMode      = "mode"
	gnomeKeyURL       = "autoconfig-url"
	gnomeCommandLimit = 10 * time.Second

	kdeProxyGroup = "Proxy Settings"
	kdeKeyMode    = "ProxyType"
	kdeKeyURL     = "Proxy Config Script"
)

var errNoSessionBus = errors.New("no desktop session bus available")

func detectLinuxDesktop(getenv func(string) string) backendID {
	if cur := getenv("XDG_CURRENT_DESKTOP"); cur != "" {
		for _, tok := range strings.Split(cur, ":") {
			switch strings.ToLower(strings.TrimSpace(tok)) {
			case "kde", "plasma":
				return backendKDE
			case "gnome":
				return backendGNOME
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(getenv("KDE_FULL_SESSION")), "true") {
		return backendKDE
	}
	if sess := strings.ToLower(strings.TrimSpace(getenv("DESKTOP_SESSION"))); sess != "" {
		if strings.Contains(sess, "kde") || strings.Contains(sess, "plasma") {
			return backendKDE
		}
		if strings.Contains(sess, "gnome") || strings.Contains(sess, "ubuntu") {
			return backendGNOME
		}
	}
	return ""
}

type cmdRunner interface {
	lookPath(name string) (string, error)
	run(ctx context.Context, path string, args ...string) ([]byte, error)
}

type gnomeBackend struct {
	runner       cmdRunner
	checkStoreFn func() error
	notifyFn     func(recovering bool) error
}

func (b *gnomeBackend) checkStore() error {
	if b.checkStoreFn != nil {
		return b.checkStoreFn()
	}
	return nil
}

func (b *gnomeBackend) id() backendID {
	return backendGNOME
}

func (b *gnomeBackend) intended(pacURL string) map[string]fieldValue {
	return map[string]fieldValue{
		fieldMode: {Present: true, Value: "auto"},
		fieldURL:  {Present: true, Value: pacURL},
	}
}

func (b *gnomeBackend) gsettingsPath() (string, error) {
	p, err := b.runner.lookPath("gsettings")
	if err != nil || p == "" {
		return "", errors.New("GNOME gsettings tool is not available")
	}
	return p, nil
}

func (b *gnomeBackend) runGSettings(args ...string) ([]byte, error) {
	bin, err := b.gsettingsPath()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gnomeCommandLimit)
	defer cancel()
	return b.runner.run(ctx, bin, args...)
}

func (b *gnomeBackend) checkPolicy() error {
	if err := b.checkStore(); err != nil {
		return err
	}
	for _, key := range []string{gnomeKeyMode, gnomeKeyURL} {
		out, err := b.runGSettings("writable", gnomeProxySchema, key)
		if err != nil {
			return fmt.Errorf("check GNOME proxy policy (%s): schema unavailable or gsettings failed", key)
		}
		switch strings.TrimSpace(string(out)) {
		case "true":
		case "false":
			return fmt.Errorf("GNOME system proxy setting %s is locked by policy (not writable)", key)
		default:
			return fmt.Errorf("check GNOME proxy policy (%s): unexpected gsettings response", key)
		}
	}
	return nil
}

func (b *gnomeBackend) read() (map[string]fieldValue, error) {
	if err := b.checkStore(); err != nil {
		return nil, err
	}
	modeOut, err := b.runGSettings("get", gnomeProxySchema, gnomeKeyMode)
	if err != nil {
		return nil, errors.New("read GNOME proxy setting mode failed")
	}
	modeVal, err := parseGVariantString(string(modeOut))
	if err != nil {
		return nil, errors.New("parse GNOME proxy setting mode failed")
	}

	urlOut, err := b.runGSettings("get", gnomeProxySchema, gnomeKeyURL)
	if err != nil {
		return nil, errors.New("read GNOME proxy setting autoconfig-url failed")
	}
	urlVal, err := parseGVariantString(string(urlOut))
	if err != nil {
		return nil, errors.New("parse GNOME proxy setting autoconfig-url failed")
	}

	return map[string]fieldValue{
		fieldMode: {Present: true, Value: modeVal},
		fieldURL:  {Present: true, Value: urlVal},
	}, nil
}

func (b *gnomeBackend) setKey(key, val string) error {
	if key != gnomeKeyMode && key != gnomeKeyURL {
		return errors.New("unsupported GNOME proxy key")
	}
	if err := b.checkStore(); err != nil {
		return err
	}
	if _, err := b.runGSettings("set", gnomeProxySchema, key, quoteGVariantString(val)); err != nil {
		return fmt.Errorf("update GNOME proxy setting %s failed", key)
	}
	out, err := b.runGSettings("get", gnomeProxySchema, key)
	if err != nil {
		return fmt.Errorf("verify GNOME proxy setting %s failed", key)
	}
	got, err := parseGVariantString(string(out))
	if err != nil || got != val {
		return fmt.Errorf("update GNOME proxy setting %s did not persist", key)
	}
	return nil
}

func (b *gnomeBackend) apply(_, intended map[string]fieldValue) error {
	// Write URL before switching mode to auto so browsers never observe auto
	// mode paired with a stale or empty URL.
	if err := b.setKey(gnomeKeyURL, intended[fieldURL].Value); err != nil {
		return err
	}
	if err := b.setKey(gnomeKeyMode, intended[fieldMode].Value); err != nil {
		return err
	}
	return nil
}

func (b *gnomeBackend) restore(prev, intended map[string]fieldValue, _ bool) (bool, error) {
	// Locked keys can mask the user's stored values. Don't classify a
	// policy override as a user edit and discard the recovery journal.
	if err := b.checkPolicy(); err != nil {
		return false, err
	}
	cur, err := b.read()
	if err != nil {
		return false, err
	}
	return restoreTwoFieldPair(
		cur, prev, intended,
		nil,
		func(fv fieldValue) error { return b.setKey(gnomeKeyMode, fv.Value) },
		func(fv fieldValue) error { return b.setKey(gnomeKeyURL, fv.Value) },
	)
}

func (b *gnomeBackend) notify(recovering bool) error {
	// gsettings writes through GIO/dconf and emits dconf notifications natively.
	if b.notifyFn != nil {
		return b.notifyFn(recovering)
	}
	return nil
}

// restoreTwoFieldPair implements shared safe restoration for 2-field (mode +
// URL) backends where apply always writes URL first and mode second.
func restoreTwoFieldPair(
	cur, prev, intended map[string]fieldValue,
	beforeWrite func() error,
	writeMode func(fieldValue) error,
	writeURL func(fieldValue) error,
) (bool, error) {
	curURL := cur[fieldURL]
	curMode := cur[fieldMode]
	wantURL := intended[fieldURL]
	wantMode := intended[fieldMode]
	prevURL := prev[fieldURL]
	prevMode := prev[fieldMode]

	urlOwned := curURL.Present && curURL.Value == wantURL.Value
	modeOwned := curMode.Present && curMode.Value == wantMode.Value

	// If URL no longer matches what we wrote, either apply failed before writing
	// URL or the user switched to their own PAC URL. Never touch either field.
	if !urlOwned {
		return false, nil
	}

	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return false, err
		}
	}

	// URL still belongs to this transaction, while mode was either never written
	// (partial apply failure) or manually changed by the user (e.g. to manual or
	// none). Restore URL only and preserve mode.
	if !modeOwned {
		if err := writeURL(prevURL); err != nil {
			return false, err
		}
		return true, nil
	}

	// Both fields are still owned by this transaction.
	if prevMode.Present && prevMode.Value == wantMode.Value {
		// User already had PAC mode active before enabling: restore URL first so
		// PAC mode transitions cleanly back to the original URL.
		if err := writeURL(prevURL); err != nil {
			return false, err
		}
		return true, nil
	}

	// Otherwise switch mode back first so browsers never see PAC mode with an
	// empty or removed URL.
	if err := writeMode(prevMode); err != nil {
		return false, err
	}
	if err := writeURL(prevURL); err != nil {
		return true, err
	}
	return true, nil
}

func quoteGVariantString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func parseGVariantString(raw string) (string, error) {
	s := strings.TrimRight(raw, "\r\n")
	if strings.HasPrefix(s, "@s ") {
		s = s[3:]
	}
	if len(s) < 2 {
		return "", errors.New("invalid GVariant string")
	}
	quote := s[0]
	if (quote != '\'' && quote != '"') || s[len(s)-1] != quote {
		return "", errors.New("invalid GVariant string")
	}
	body := s[1 : len(s)-1]

	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			if body[i] == quote {
				return "", errors.New("unescaped quote in GVariant string")
			}
			b.WriteByte(body[i])
			continue
		}
		i++
		if i >= len(body) {
			return "", errors.New("truncated escape in GVariant string")
		}
		switch body[i] {
		case '\\':
			b.WriteByte('\\')
		case '\'':
			b.WriteByte('\'')
		case '"':
			b.WriteByte('"')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case 'u':
			if i+4 >= len(body) {
				return "", errors.New("truncated unicode escape in GVariant string")
			}
			v, err := strconv.ParseUint(body[i+1:i+5], 16, 32)
			if err != nil {
				return "", errors.New("invalid unicode escape in GVariant string")
			}
			b.WriteRune(rune(v))
			i += 4
		case 'U':
			if i+8 >= len(body) {
				return "", errors.New("truncated unicode escape in GVariant string")
			}
			v, err := strconv.ParseUint(body[i+1:i+9], 16, 32)
			if err != nil {
				return "", errors.New("invalid unicode escape in GVariant string")
			}
			b.WriteRune(rune(v))
			i += 8
		default:
			return "", errors.New("unsupported escape in GVariant string")
		}
	}
	return b.String(), nil
}

// --- KDE backend ---

type kdeStore interface {
	systemConfigPaths() []string
	userConfigPath() (string, error)
	readFile(path string) ([]byte, error)
	checkWritable(path string) error
	writeFileAtomic(path string, data []byte) error
}

type kdeBackend struct {
	store    kdeStore
	notifyFn func(recovering bool) error
}

func (b *kdeBackend) id() backendID {
	return backendKDE
}

func (b *kdeBackend) intended(pacURL string) map[string]fieldValue {
	return map[string]fieldValue{
		fieldMode: {Present: true, Value: "2"},
		fieldURL:  {Present: true, Value: pacURL},
	}
}

func (b *kdeBackend) checkPolicy() error {
	for _, sysPath := range b.store.systemConfigPaths() {
		data, err := b.store.readFile(sysPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return errors.New("check KDE system proxy policy failed")
		}
		if locked, _ := inspectKConfigProxy(data); locked {
			return errors.New("KDE proxy settings are locked by system kiosk policy")
		}
	}

	userPath, err := b.store.userConfigPath()
	if err != nil {
		return fmt.Errorf("locate KDE kioslaverc: %w", err)
	}
	if data, err := b.store.readFile(userPath); err == nil {
		locked, badMod := inspectKConfigProxy(data)
		if locked {
			return errors.New("KDE proxy settings are locked as immutable in kioslaverc")
		}
		if badMod {
			return errors.New("existing KDE proxy setting uses an unsupported KConfig modifier; refusing to overwrite")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read KDE kioslaverc: %w", err)
	}

	if err := b.store.checkWritable(userPath); err != nil {
		return fmt.Errorf("KDE kioslaverc is not writable: %w", err)
	}
	return nil
}

func (b *kdeBackend) read() (map[string]fieldValue, error) {
	userPath, err := b.store.userConfigPath()
	if err != nil {
		return nil, fmt.Errorf("locate KDE kioslaverc: %w", err)
	}
	data, err := b.store.readFile(userPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]fieldValue{
				fieldMode: {Present: false},
				fieldURL:  {Present: false},
			}, nil
		}
		return nil, fmt.Errorf("read KDE kioslaverc: %w", err)
	}
	if locked, badMod := inspectKConfigProxy(data); locked {
		return nil, errors.New("KDE proxy settings are locked as immutable in kioslaverc")
	} else if badMod {
		return nil, errors.New("existing KDE proxy setting uses an unsupported KConfig modifier; refusing to overwrite")
	}

	modeVal, urlVal := parseKConfigProxy(data)
	return map[string]fieldValue{
		fieldMode: modeVal,
		fieldURL:  urlVal,
	}, nil
}

func (b *kdeBackend) writeField(key string, fv fieldValue) error {
	userPath, err := b.store.userConfigPath()
	if err != nil {
		return fmt.Errorf("locate KDE kioslaverc: %w", err)
	}
	data, err := b.store.readFile(userPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read KDE kioslaverc: %w", err)
	}
	updated := updateKConfigProxyKey(data, key, fv)
	if err := b.store.writeFileAtomic(userPath, updated); err != nil {
		return fmt.Errorf("write KDE proxy setting %s: %w", key, err)
	}
	return nil
}

func (b *kdeBackend) apply(_, intended map[string]fieldValue) error {
	if err := b.writeField(kdeKeyURL, intended[fieldURL]); err != nil {
		return err
	}
	if err := b.writeField(kdeKeyMode, intended[fieldMode]); err != nil {
		return err
	}
	return nil
}

func (b *kdeBackend) restore(prev, intended map[string]fieldValue, _ bool) (bool, error) {
	cur, err := b.read()
	if err != nil {
		return false, err
	}
	return restoreTwoFieldPair(
		cur, prev, intended,
		b.checkPolicy,
		func(fv fieldValue) error { return b.writeField(kdeKeyMode, fv) },
		func(fv fieldValue) error { return b.writeField(kdeKeyURL, fv) },
	)
}

func (b *kdeBackend) notify(recovering bool) error {
	if b.notifyFn == nil {
		return nil
	}
	if err := b.notifyFn(recovering); err != nil {
		if recovering && errors.Is(err, errNoSessionBus) {
			return nil
		}
		return fmt.Errorf("notify KDE proxy settings change: %w", err)
	}
	return nil
}

func inspectKConfigProxy(data []byte) (locked bool, unsupportedModifier bool) {
	lines := splitKConfigLines(data)
	inHeader := true
	inProxyGroup := false

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if inHeader && line == "[$i]" {
			return true, false
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inHeader = false
			if isImmutableProxyGroupHeader(line) {
				return true, false
			}
			inProxyGroup = line == "["+kdeProxyGroup+"]"
			continue
		}
		if !inProxyGroup {
			continue
		}
		eq := strings.IndexByte(raw, '=')
		if eq < 0 {
			continue
		}
		rawKey := strings.TrimSpace(raw[:eq])
		baseKey, mod := splitKConfigKey(rawKey)
		if baseKey != kdeKeyMode && baseKey != kdeKeyURL {
			continue
		}
		if strings.Contains(mod, "$i") {
			return true, false
		}
		if mod != "" {
			unsupportedModifier = true
		}
	}
	return false, unsupportedModifier
}

func isImmutableProxyGroupHeader(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "["+kdeProxyGroup+"]") {
		return false
	}
	rest := trimmed[len("["+kdeProxyGroup+"]"):]
	return strings.Contains(rest, "[$i]") || strings.Contains(rest, "$i")
}

func splitKConfigKey(rawKey string) (base, mod string) {
	idx := strings.IndexByte(rawKey, '[')
	if idx < 0 {
		return rawKey, ""
	}
	return strings.TrimSpace(rawKey[:idx]), rawKey[idx:]
}

func parseKConfigProxy(data []byte) (modeVal, urlVal fieldValue) {
	lines := splitKConfigLines(data)
	inProxyGroup := false

	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inProxyGroup = trimmed == "["+kdeProxyGroup+"]"
			continue
		}
		if !inProxyGroup {
			continue
		}
		eq := strings.IndexByte(raw, '=')
		if eq < 0 {
			continue
		}
		rawKey := strings.TrimSpace(raw[:eq])
		val := raw[eq+1:]
		switch rawKey {
		case kdeKeyMode:
			modeVal = fieldValue{Present: true, Value: val}
		case kdeKeyURL:
			urlVal = fieldValue{Present: true, Value: val}
		}
	}
	return modeVal, urlVal
}

func updateKConfigProxyKey(data []byte, key string, fv fieldValue) []byte {
	lines := splitKConfigLines(data)
	var out []string

	inProxyGroup := false
	foundSection := false
	written := false
	lastProxyEnd := -1

	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if inProxyGroup && !written && fv.Present {
				out = append(out, key+"="+fv.Value)
				written = true
			}
			inProxyGroup = trimmed == "["+kdeProxyGroup+"]"
			if inProxyGroup {
				foundSection = true
			}
			out = append(out, raw)
			if inProxyGroup {
				lastProxyEnd = len(out)
			}
			continue
		}

		if inProxyGroup {
			if eq := strings.IndexByte(raw, '='); eq >= 0 && strings.TrimSpace(raw[:eq]) == key {
				if fv.Present && !written {
					out = append(out, key+"="+fv.Value)
					written = true
					lastProxyEnd = len(out)
				}
				// Drop duplicate or deleted occurrences.
				continue
			}
			out = append(out, raw)
			lastProxyEnd = len(out)
			continue
		}

		out = append(out, raw)
	}

	if fv.Present && !written {
		if foundSection && lastProxyEnd >= 0 {
			next := make([]string, 0, len(out)+1)
			next = append(next, out[:lastProxyEnd]...)
			next = append(next, key+"="+fv.Value)
			next = append(next, out[lastProxyEnd:]...)
			out = next
		} else {
			if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
				out = append(out, "")
			}
			out = append(out, "["+kdeProxyGroup+"]", key+"="+fv.Value)
		}
	}

	if !fv.Present {
		out = pruneEmptyProxyGroup(out)
	}

	if len(out) == 0 {
		return nil
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

func pruneEmptyProxyGroup(lines []string) []string {
	var res []string
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "["+kdeProxyGroup+"]" {
			res = append(res, lines[i])
			continue
		}
		j := i + 1
		hasContent := false
		for j < len(lines) {
			t := strings.TrimSpace(lines[j])
			if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
				break
			}
			if t != "" {
				hasContent = true
			}
			j++
		}
		if hasContent {
			res = append(res, lines[i:j]...)
		} else {
			// Also trim a single leading blank separator line if one preceded the
			// empty section we are pruning.
			if len(res) > 0 && strings.TrimSpace(res[len(res)-1]) == "" {
				res = res[:len(res)-1]
			}
		}
		i = j - 1
	}
	return res
}

func splitKConfigLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}
