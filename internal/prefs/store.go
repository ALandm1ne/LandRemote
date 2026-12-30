package prefs

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

const SchemaVersion = 1

var (
	ErrVersion = errors.New("prefs: unsupported schema version")
	ErrCorrupt = errors.New("prefs: corrupt preferences")
)

// Config is one snapshot. Peer keys are stable device identities supplied by
// the caller. They are opaque and never participate in path construction.
type Config struct {
	Version int                     `json:"version"`
	Global  Prefs                   `json:"global"`
	Peers   map[string]PeerOverride `json:"peers,omitzero"`
}

func DefaultConfig() Config {
	return Config{Version: SchemaVersion, Global: Defaults(), Peers: make(map[string]PeerOverride)}
}

func (c Config) ForPeer(id string) Prefs {
	return ResolveForPeer(c.Global, c.Peers[id])
}

// SetPeer drops only a wholly inherited device. Pointers to zero and false
// remain distinct from missing fields even when they match the global value.
func (c *Config) SetPeer(id string, o PeerOverride) {
	if reflect.ValueOf(o).IsZero() {
		delete(c.Peers, id)
		return
	}
	if c.Peers == nil {
		c.Peers = make(map[string]PeerOverride)
	}
	c.Peers[id] = o
}

func (c Config) Validate() error {
	if c.Version != SchemaVersion {
		return ErrVersion
	}
	if err := c.Global.Validate(); err != nil {
		return err
	}
	for id, peer := range c.Peers {
		if strings.TrimSpace(id) == "" || !utf8.ValidString(id) {
			return errors.New("prefs: invalid peer ID")
		}
		if !peer.validHistory() {
			return errors.New("prefs: invalid connection history")
		}
		// merge suppresses stored bounds when memory is disabled. Still
		// validate the dormant override before it can be published.
		if r := peer.Viewport.SavedWindowRect; r != nil && *r != (WindowRect{}) && !r.valid() {
			return errors.New("prefs: invalid peer bounds")
		}
		if err := peer.merge(c.Global).Validate(); err != nil {
			return fmt.Errorf("peer override: %w", err)
		}
	}
	return nil
}

// Load accepts old partial files. An editor must also prove the source can
// round-trip without dropping fields. Check the original object names (even
// inside custom UnmarshalJSON types), before aliases or duplicates collapse.
func checkEditable(data []byte) error {
	var raw map[string]any
	if err := jsonv2.Unmarshal(data, &raw); err != nil {
		return err
	}
	return checkFields(raw, reflect.TypeFor[Config]())
}

func checkFields(object map[string]any, schema reflect.Type) error {
	if schema == reflect.TypeFor[WindowRect]() && len(object) != 4 {
		return ErrCorrupt
	}
	for key, value := range object {
		var field reflect.Type
		if schema.Kind() == reflect.Map {
			field = schema.Elem()
		} else if schema.Kind() == reflect.Struct {
			for i := range schema.NumField() {
				f := schema.Field(i)
				if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name == key {
					field = f.Type
					break
				}
			}
		}
		if field == nil {
			return fmt.Errorf("prefs: unsupported field %q", key)
		}
		// Malformed shortcut values are repaired independently on read.
		// Still reject unknown action names on an editable snapshot.
		if schema == reflect.TypeFor[ViewerShortcuts]() || (field == reflect.TypeFor[ViewerShortcuts]() && value == nil) {
			continue
		}
		// v1 used an explicit null endpoint to resume global inheritance.
		if value == nil && !(schema == reflect.TypeFor[AudioOverride]() && key == "outputDeviceId") {
			return ErrCorrupt
		}
		if nested, ok := value.(map[string]any); ok {
			if field.Kind() == reflect.Pointer {
				field = field.Elem()
			}
			if err := checkFields(nested, field); err != nil {
				return err
			}
		}
	}
	return nil
}

// Store publishes a single JSON file. Use Update for read-modify-write.
// The in-process lock also covers independently constructed handles. Multiple
// processes editing one path must share the application's writer lease.
type Store struct{ path string }

func NewStore(path string) *Store { return &Store{path: path} }

var storeMu sync.Mutex

// Load returns defaults for a missing file. On corruption it preserves the
// bytes beside the file, repairs it with sharing disabled, and reports
// ErrCorrupt. I/O errors and future versions never trigger replacement.
func (s *Store) Load() (Config, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	return s.load()
}

func (s *Store) load() (Config, error) {
	fallback := DefaultConfig()
	fallback.Global.Transfer.ClipboardSync = false
	fallback.Global.Transfer.FileDropEnabled = false
	if s.path == "" {
		return fallback, errors.New("prefs: empty path")
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultConfig(), nil
	}
	if err != nil {
		return fallback, err
	}
	c, err := decode(data)
	if err == nil {
		return c, nil
	}
	if errors.Is(err, ErrVersion) {
		return fallback, err
	}
	backup, backupErr := writeTemp(s.path+".corrupt-", data)
	if backupErr != nil {
		return fallback, fmt.Errorf("%w: backup failed: %w", ErrCorrupt, backupErr)
	}
	if repairErr := s.save(fallback); repairErr != nil {
		return fallback, fmt.Errorf("%w: backed up to %s, repair failed: %w", ErrCorrupt, backup, repairErr)
	}
	return fallback, fmt.Errorf("%w: %v (backed up to %s)", ErrCorrupt, err, backup)
}

// ValidJSONUnicode complements JSON syntax checks. encoding/json replaces
// malformed UTF-8 or UTF-16 escapes with U+FFFD, which can change opaque IDs.
func ValidJSONUnicode(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	unit := func(b []byte) (rune, bool) {
		if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(b[2:6]), 16, 16)
		return rune(v), err == nil
	}
	for {
		i := bytes.IndexByte(data, '\\')
		if i < 0 {
			return true
		}
		data = data[i:]
		if len(data) < 2 {
			return false
		}
		if data[1] != 'u' {
			data = data[2:] // Includes an escaped backslash before literal "u".
			continue
		}
		first, ok := unit(data)
		if !ok {
			return false
		}
		data = data[6:]
		if utf16.IsSurrogate(first) {
			second, ok := unit(data)
			if !ok || utf16.DecodeRune(first, second) == utf8.RuneError {
				return false
			}
			data = data[6:]
		}
	}
}

func decode(data []byte) (Config, error) {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Config{}, err
	}
	if header.Version > SchemaVersion {
		return Config{}, ErrVersion
	}
	if header.Version != SchemaVersion || !ValidJSONUnicode(data) {
		return Config{}, ErrCorrupt
	}
	// Missing fields inherit defaults. A null object is damage and could
	// otherwise discard a peer's sharing restrictions without warning.
	c := DefaultConfig()
	var doc struct {
		Global *Prefs                   `json:"global"`
		Peers  map[string]*PeerOverride `json:"peers"`
	}
	doc.Global = &c.Global
	doc.Peers = make(map[string]*PeerOverride)
	if err := json.Unmarshal(data, &doc); err != nil {
		return Config{}, err
	}
	if doc.Global == nil || doc.Peers == nil {
		return Config{}, ErrCorrupt
	}
	for id, o := range doc.Peers {
		if o == nil {
			return Config{}, ErrCorrupt
		}
		// Discard untrusted route strings without losing sharing restrictions
		// or other settings because of damage to optional history.
		if !o.validHistory() {
			o.LastConnectedAt, o.LastRoute, o.LastRTTMs = 0, "", 0
		}
		c.Peers[id] = *o
	}
	return c, c.Validate()
}

// Save replaces the complete snapshot. Validate before touching the existing
// file, and check its version before replacing it.
func (s *Store) Save(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	if _, err := s.load(); err != nil {
		return err
	}
	return s.save(c)
}

// Update publishes only if edit and validation both succeed. The callback runs
// under the writer lock and must not call Store methods.
func (s *Store) Update(edit func(*Config) error) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	c, err := s.load()
	if err != nil {
		return err
	}
	if err := edit(&c); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	return s.save(c)
}

func (s *Store) save(c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	name, err := writeTemp(s.path+".tmp-", append(data, '\n'))
	if err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// Keep the temporary file on the destination filesystem. Close before renaming
// so the replacement also works on platforms with mandatory file sharing.
func writeTemp(prefix string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(prefix), filepath.Base(prefix))
	if err != nil {
		return "", err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
