package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"landremote/internal/prefs"
	"landremote/internal/rendezvous"
)

func prefsStorePath(dir string) (string, error) {
	if dir == "" {
		dir = rendezvous.DefaultStateDir
	}
	return canonicalStorePath(filepath.Join(dir, "prefs.json"))
}

func normalizePeerPrefID(id string) (string, error) {
	if len(id) != 64 {
		return "", errors.New("invalid paired device ID")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", errors.New("invalid paired device ID")
	}
	return strings.ToLower(id), nil
}

// The same lease protects controller-ui.json and the initial import. Taking a
// second lock would deadlock on platforms with a single process-wide mutex.
type lockedPrefs struct {
	path    string
	store   *prefs.Store
	config  prefs.Config
	missing bool
}

func withLockedPrefs(path string, allowed func() bool, use func(*lockedPrefs) error) error {
	if path == "" {
		return errors.New("preference directory unavailable")
	}
	unlock, err := lockStore(path)
	if err != nil {
		return err
	}
	defer unlock()
	if allowed != nil && !allowed() {
		return context.Canceled
	}
	s := lockedPrefs{path: path, store: prefs.NewStore(path)}
	s.config, err = s.store.LoadExisting()
	if errors.Is(err, os.ErrNotExist) {
		s.missing = true
		s.config = prefs.DefaultConfig()
	} else if err != nil {
		return err
	}
	return use(&s)
}

type peerPrefsKey struct{ path, id string }

func peerPrefsFor(dir, id string) (peerPrefsKey, error) {
	id, err := normalizePeerPrefID(id)
	if err != nil {
		return peerPrefsKey{}, err
	}
	path, err := prefsStorePath(dir)
	if err != nil {
		return peerPrefsKey{}, err
	}
	return peerPrefsKey{path, id}, nil
}

// Legacy paths are for import only.
func peerConfigPath(dir, id, kind string) (string, error) {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return "", err
	}
	return k.legacyPath(kind), nil
}

func (k peerPrefsKey) legacyPath(kind string) string {
	return filepath.Join(filepath.Dir(k.path), "peer-"+kind+"-"+k.id+".json")
}

func (k peerPrefsKey) readPrefs(kind string) (prefs.Config, error) {
	var c prefs.Config
	err := withLockedPrefs(k.path, nil, func(s *lockedPrefs) error {
		c = s.config
		if !s.missing {
			return nil
		}
		raw, err := os.ReadFile(k.legacyPath(kind))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		c.Peers[k.id], err = prefs.FromLegacyPeerPrefsJSON(raw)
		return err
	})
	return c, err
}

// A replacement or reset (required == "") can repair damaged legacy data.
// A partial edit requires a valid legacy snapshot for the target peer.
func (k peerPrefsKey) updatePrefs(required string, allowed func() bool, edit func(*prefs.PeerOverride, prefs.Prefs) error) error {
	return withLockedPrefs(k.path, allowed, func(s *lockedPrefs) error {
		if s.missing {
			if err := s.importLegacy(k.id, required); err != nil {
				return err
			}
		}
		c := &s.config
		o := c.Peers[k.id]
		if err := edit(&o, c.ForPeer(k.id)); err != nil {
			return err
		}
		if reflect.ValueOf(o).IsZero() {
			delete(c.Peers, k.id)
		} else {
			c.Peers[k.id] = o
		}
		// Sharing authorization or an output request can expire even
		// while the staged file syncs. Recheck before each rename.
		if required != "transfer" && allowed == nil {
			return s.store.Save(*c)
		}
		if err := c.Validate(); err != nil {
			return err
		}
		return writePreferenceJSONIf(s.path, ".prefs-*", c, allowed)
	})
}

func (s *lockedPrefs) uiPath() string {
	return filepath.Join(filepath.Dir(s.path), "controller-ui.json")
}

// Import sections independently. A damaged transfer file must never turn
// into inherited permission. I/O failures abort so a retry can recover data.
func (s *lockedPrefs) importLegacy(id, required string) error {
	dir := filepath.Dir(s.path)
	if id != "" { // UI saves supply both global audio fields themselves.
		raw, err := os.ReadFile(s.uiPath())
		if err == nil {
			if a, err := prefs.FromLegacyControllerAudioJSON(raw); err == nil {
				s.config.Global.Audio = prefs.ResolveForPeer(s.config.Global, prefs.PeerOverride{Audio: a}).Audio
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		stem, ok := strings.CutPrefix(name, "peer-")
		if !ok || !strings.HasSuffix(stem, ".json") {
			continue
		}
		kind, key, ok := strings.Cut(strings.TrimSuffix(stem, ".json"), "-")
		if !ok || (kind != "media" && kind != "display" && kind != "transfer") {
			continue
		}
		key, err := normalizePeerPrefID(key)
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		part, err := prefs.FromLegacyPeerPrefsJSON(raw)
		if err != nil && key == id && required != "" {
			return fmt.Errorf("legacy %s preferences: %w", kind, err)
		}
		if err != nil && kind != "transfer" {
			continue
		}
		o := s.config.Peers[key]
		switch kind {
		case "media":
			o.Media, o.Audio = part.Media, part.Audio
		case "display":
			o.Display = part.Display
		case "transfer":
			o.Transfer = part.Transfer // closed on decode error
		}
		s.config.Peers[key] = o
	}
	return nil
}

// Keep inherited settings sparse during partial edits.
func setOverride[T comparable](dst **T, before, after T, replace bool) {
	if replace || before != after {
		*dst = new(after)
	}
}

func writePreferenceJSON(path, pattern string, c any) error {
	return writePreferenceJSONIf(path, pattern, c, nil)
}

func writePreferenceJSONIf(path, pattern string, c any, allowed func() bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = publishPolicyIf(f.Name(), path, allowed)
	}
	return err
}

func removeAllPeerPrefs(dir, id string) error {
	k, err := peerPrefsFor(dir, id)
	if err != nil {
		return err
	}
	err = withLockedPrefs(k.path, nil, func(s *lockedPrefs) error {
		if !s.missing {
			if _, ok := s.config.Peers[k.id]; ok {
				delete(s.config.Peers, k.id)
				if saveErr := s.store.Save(s.config); saveErr != nil {
					return saveErr
				}
			}
		}
		for _, kind := range []string{"media", "display", "transfer"} {
			if rmErr := os.Remove(k.legacyPath(kind)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
		return nil
	})
	preferencesByPath.Delete(k)
	return err
}

func clearAllPeerPrefs(dir string) error {
	path, err := prefsStorePath(dir)
	if err != nil {
		return err
	}
	err = withLockedPrefs(path, nil, func(s *lockedPrefs) error {
		if !s.missing && len(s.config.Peers) > 0 {
			s.config.Peers = make(map[string]prefs.PeerOverride)
			if saveErr := s.store.Save(s.config); saveErr != nil {
				return saveErr
			}
		}
		storeDir := filepath.Dir(path)
		entries, readErr := os.ReadDir(storeDir)
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			stem, ok := strings.CutPrefix(name, "peer-")
			if !ok || !strings.HasSuffix(stem, ".json") {
				continue
			}
			kind, key, ok := strings.Cut(strings.TrimSuffix(stem, ".json"), "-")
			if !ok || (kind != "media" && kind != "display" && kind != "transfer") {
				continue
			}
			if _, err := normalizePeerPrefID(key); err != nil {
				continue
			}
			if rmErr := os.Remove(filepath.Join(storeDir, name)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
		return nil
	})
	preferencesByPath.Range(func(key, _ any) bool {
		if k, ok := key.(peerPrefsKey); ok && k.path == path {
			preferencesByPath.Delete(key)
		}
		return true
	})
	return err
}
