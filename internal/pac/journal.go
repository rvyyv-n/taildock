package pac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	journalVersion  = 1
	journalFileName = "journal.json"
	maxJournalBytes = 64 * 1024
)

type backendID string

const (
	backendWindows backendID = "windows"
	backendGNOME   backendID = "gnome"
	backendKDE     backendID = "kde"
)

const (
	fieldAutoConfigURL = "auto_config_url"
	fieldMode          = "mode"
	fieldURL           = "autoconfig_url"
)

type fieldValue struct {
	Present bool   `json:"present"`
	Value   string `json:"value,omitempty"`
	Type    uint32 `json:"type,omitempty"`
}

type journalRecord struct {
	Version  int                   `json:"version"`
	Backend  backendID             `json:"backend"`
	PACURL   string                `json:"pac_url"`
	Previous map[string]fieldValue `json:"previous"`
	Intended map[string]fieldValue `json:"intended"`
}

var errJournalCorrupt = errors.New("PAC recovery journal is unreadable or corrupt; refusing to overwrite existing recovery state")

func parseJournal(data []byte) (*journalRecord, error) {
	if len(data) == 0 || len(data) > maxJournalBytes {
		return nil, errJournalCorrupt
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var rec journalRecord
	if err := dec.Decode(&rec); err != nil {
		return nil, errJournalCorrupt
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errJournalCorrupt
	}
	if err := validateJournal(&rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func validateJournal(rec *journalRecord) error {
	if rec == nil || rec.Version != journalVersion {
		return errJournalCorrupt
	}
	if err := validatePACURL(rec.PACURL); err != nil {
		return errJournalCorrupt
	}
	if rec.Previous == nil || rec.Intended == nil {
		return errJournalCorrupt
	}

	switch rec.Backend {
	case backendWindows:
		if len(rec.Previous) != 1 || len(rec.Intended) != 1 {
			return errJournalCorrupt
		}
		prev, okPrev := rec.Previous[fieldAutoConfigURL]
		want, okWant := rec.Intended[fieldAutoConfigURL]
		if !okPrev || !okWant {
			return errJournalCorrupt
		}
		if prev.Present {
			if prev.Type != regSZ && prev.Type != regExpandSZ {
				return errJournalCorrupt
			}
		} else if prev.Value != "" || prev.Type != 0 {
			return errJournalCorrupt
		}
		if !want.Present || want.Value != rec.PACURL || want.Type != regSZ {
			return errJournalCorrupt
		}
		return nil

	case backendGNOME:
		return validateTwoFieldJournal(rec, "auto")

	case backendKDE:
		return validateTwoFieldJournal(rec, "2")

	default:
		return errJournalCorrupt
	}
}

func validateTwoFieldJournal(rec *journalRecord, wantMode string) error {
	if len(rec.Previous) != 2 || len(rec.Intended) != 2 {
		return errJournalCorrupt
	}
	prevMode, okPM := rec.Previous[fieldMode]
	prevURL, okPU := rec.Previous[fieldURL]
	wantModeVal, okWM := rec.Intended[fieldMode]
	wantURLVal, okWU := rec.Intended[fieldURL]
	if !okPM || !okPU || !okWM || !okWU {
		return errJournalCorrupt
	}
	if prevMode.Type != 0 || prevURL.Type != 0 || wantModeVal.Type != 0 || wantURLVal.Type != 0 {
		return errJournalCorrupt
	}
	if !prevMode.Present && prevMode.Value != "" {
		return errJournalCorrupt
	}
	if !prevURL.Present && prevURL.Value != "" {
		return errJournalCorrupt
	}
	switch rec.Backend {
	case backendGNOME:
		if !prevMode.Present || !prevURL.Present || strings.ContainsRune(prevURL.Value, 0) {
			return errJournalCorrupt
		}
		switch prevMode.Value {
		case "none", "manual", "auto":
		default:
			return errJournalCorrupt
		}
	case backendKDE:
		// KConfig stores each setting on one line.
		if strings.ContainsAny(prevMode.Value, "\r\n\x00") || strings.ContainsAny(prevURL.Value, "\r\n\x00") {
			return errJournalCorrupt
		}
	}
	if !wantModeVal.Present || wantModeVal.Value != wantMode {
		return errJournalCorrupt
	}
	if !wantURLVal.Present || wantURLVal.Value != rec.PACURL {
		return errJournalCorrupt
	}
	return nil
}

func readJournal(path string) (*journalRecord, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errJournalCorrupt
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: open failed", errJournalCorrupt)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read failed", errJournalCorrupt)
	}
	if len(data) > maxJournalBytes {
		return nil, errJournalCorrupt
	}
	return parseJournal(data)
}

func writeJournalAtomically(path string, rec *journalRecord) error {
	if err := validateJournal(rec); err != nil {
		return err
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		return errors.New("encode PAC recovery journal failed")
	}
	encoded = append(encoded, '\n')
	if len(encoded) > maxJournalBytes {
		return errors.New("PAC recovery journal exceeds maximum size")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create PAC state directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".pac-journal-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary PAC journal: %w", err)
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
		return fmt.Errorf("restrict temporary PAC journal permissions: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary PAC journal: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary PAC journal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary PAC journal: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("publish PAC journal: %w", err)
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func removeJournal(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove PAC recovery journal: %w", err)
	}
	syncDir(filepath.Dir(path))
	return nil
}
