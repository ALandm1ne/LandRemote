package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	path           string
	store          *prefs.Store
	config         prefs.Config
	missing        bool
	stagedViewport bool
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
		if staged, ok := legacyViewports.Load(path); ok {
			s.stagedViewport = true
			s.config.Global.Viewport = staged.(prefs.ViewportPrefs)
		}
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
		c.Peers[k.id], err = legacyPeerSection(raw, kind)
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
		c.SetPeer(k.id, o)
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

func legacyGlobal(raw []byte) (prefs.Prefs, error) {
	var ui struct {
		ExperimentalFeatures bool            `json:"experimentalFeatures"`
		Volume               json.RawMessage `json:"audioVolume"`
	}
	if jsonv2.Unmarshal(raw, &ui) != nil || string(ui.Volume) == "null" {
		return prefs.Prefs{}, prefs.ErrCorrupt
	}
	a, err := prefs.FromLegacyControllerAudioJSON(raw)
	if err != nil {
		return prefs.Prefs{}, err
	}
	g := prefs.ResolveForPeer(prefs.Defaults(), prefs.PeerOverride{Audio: a})
	g.ExperimentalFeatures = ui.ExperimentalFeatures
	return g, nil
}

// Some legacy media files also carry the optional codec and chroma fields
// added after the original five-field bridge format.
func legacyPeerSection(raw []byte, kind string) (prefs.PeerOverride, error) {
	if !jsontext.Value(raw).IsValid() {
		return prefs.PeerOverride{}, prefs.ErrCorrupt
	}
	if kind == "transfer" {
		// Case aliases can override a previous false when decoded by v1.
		if _, err := qtFields(raw, "clipboardSync", "fileTransfer"); err != nil {
			return prefs.PeerOverride{}, prefs.ErrCorrupt
		}
	}
	o, err := prefs.FromLegacyPeerPrefsJSON(raw)
	if err != nil || kind != "media" {
		return o, err
	}
	type video struct {
		Codec     *string `json:"videoCodec"`
		Chroma444 *bool   `json:"chroma444"`
	}
	var ext struct {
		video
		MediaPrefs *video `json:"mediaPrefs"`
	}
	if err := json.Unmarshal(raw, &ext); err != nil {
		return o, err
	}
	if ext.MediaPrefs != nil {
		ext.video = *ext.MediaPrefs
	}
	if ext.Codec != nil && *ext.Codec != "" {
		if normalized, ok := rendezvous.NormalizeVideoCodec(*ext.Codec); !ok || normalized != *ext.Codec {
			return o, prefs.ErrCorrupt
		}
		o.Media.Codec = ext.Codec
	}
	o.Media.Chroma444 = ext.Chroma444
	return o, nil
}

// All first writers stage the same complete import under the prefs lease.
// No legacy file is rewritten while building the candidate snapshot.
func (s *lockedPrefs) importLegacy(id, required string) error {
	dir := filepath.Dir(s.path)
	raw, err := os.ReadFile(s.uiPath())
	if err == nil {
		g, err := legacyGlobal(raw)
		if err != nil {
			return err
		}
		s.config.Global.Audio = g.Audio
		s.config.Global.ExperimentalFeatures = g.ExperimentalFeatures
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		stem, ok := strings.CutPrefix(name, "peer-")
		if !ok || !strings.HasSuffix(stem, ".json") {
			continue
		}
		kind, key, ok := strings.Cut(strings.TrimSuffix(stem, ".json"), "-")
		if !ok || (kind != "media" && kind != "audio" && kind != "display" && kind != "transfer") {
			continue
		}
		key, err := normalizePeerPrefID(key)
		if err != nil {
			continue
		}
		if seen[kind+key] {
			return fmt.Errorf("duplicate legacy %s preferences", kind)
		}
		seen[kind+key] = true
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		part, err := legacyPeerSection(raw, kind)
		if err != nil {
			switch {
			case kind == "transfer" && (key != id || required != "transfer"):
				part.Transfer = prefs.TransferOverride{ClipboardSync: new(false), FileDropEnabled: new(false)}
			case !s.stagedViewport && required != "viewport" && (key == id && required == "" || key != id && !json.Valid(raw)):
				// Preserve v1 repair/reset of a damaged device, and its
				// tolerance for unrelated, unreadable legacy sections.
				continue
			default:
				return fmt.Errorf("legacy %s preferences: %w", kind, err)
			}
		}
		o := s.config.Peers[key]
		switch kind {
		case "media", "audio":
			if kind == "media" {
				o.Media = part.Media
			}
			a, b := &o.Audio, part.Audio
			if !mergeLegacyField(&a.Volume, b.Volume) || !mergeLegacyField(&a.Muted, b.Muted) ||
				!mergeLegacyField(&a.OutputDeviceID, b.OutputDeviceID) || !mergeLegacyField(&a.JitterMode, b.JitterMode) ||
				!mergeLegacyField(&a.OpusBitrateKbps, b.OpusBitrateKbps) {
				return errors.New("conflicting legacy audio preferences")
			}
		case "display":
			o.Display = part.Display
		case "transfer":
			o.Transfer = part.Transfer // closed on decode error
		}
		s.config.SetPeer(key, o)
	}
	return nil
}

func mergeLegacyField[T comparable](dst **T, value *T) bool {
	if value == nil {
		return true
	}
	if *dst != nil && **dst != *value {
		return false
	}
	*dst = value
	return true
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
