package prefs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		if err := peer.merge(c.Global).Validate(); err != nil {
			return fmt.Errorf("peer override: %w", err)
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
	if header.Version != SchemaVersion || !utf8.Valid(data) {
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
