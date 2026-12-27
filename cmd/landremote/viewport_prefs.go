package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"

	"landremote/internal/prefs"
)

type viewportScope string

const (
	viewportScopeGlobal viewportScope = "global"
	viewportScopePeer   viewportScope = "peer"
)

var (
	errViewportConflict = errors.New("viewport preference conflict")
	errViewportInvalid  = prefs.ErrInvalidPatch
)

type viewportPatch = prefs.ViewportPatch

type viewportSnapshot struct {
	Global    prefs.ViewportPrefs    `json:"global"`
	Override  prefs.ViewportOverride `json:"override"`
	Effective prefs.ViewportPrefs    `json:"effective"`
	Revision  uint64                 `json:"revision,string"`
}

func decodeViewportPatch(raw json.RawMessage) (viewportPatch, error) {
	var patch viewportPatch
	fields, err := qtFields(raw, "scaleMode", "defaultWindowed", "edgePanEnabled", "rememberWindowBounds", "savedWindowRect", "resetFields")
	if err != nil || len(fields) == 0 || json.Unmarshal(raw, &patch) != nil {
		return viewportPatch{}, errViewportInvalid
	}
	if rect := fields["savedWindowRect"]; rect != nil {
		keys, err := qtFields(rect, "x", "y", "width", "height")
		if err != nil || len(keys) != 4 {
			return viewportPatch{}, errViewportInvalid
		}
	}
	if len(fields) == 1 && fields["resetFields"] != nil && len(patch.ResetFields) == 0 {
		return viewportPatch{}, errViewportInvalid
	}
	// Reject duplicate/conflicting directives and malformed enum values
	// before dispatch. The writer also checks the actual effective settings.
	c := prefs.DefaultConfig()
	if err := patch.ApplyTo(&c, "peer"); err != nil {
		return viewportPatch{}, err
	}
	return patch, nil
}

// Only the trusted workbench stages these keys. The state directory belongs
// to the Bridge, never to the request. A staged hint is consulted only after
// LoadExisting confirms absence under that directory's writer lease.
var legacyViewports sync.Map // canonical prefs path -> prefs.ViewportPrefs

func stageLegacyViewport(dir string, raw json.RawMessage) error {
	fields, err := qtFields(raw, "scaleMode", "edgePanEnabled", "savedWindowRect")
	if err != nil {
		return errViewportInvalid
	}
	c := prefs.DefaultConfig()
	if len(fields) != 0 {
		patch, err := decodeViewportPatch(raw)
		if err != nil {
			return err
		}
		if err := patch.ApplyTo(&c, ""); err != nil {
			return err
		}
	}
	path, err := prefsStorePath(dir)
	if err != nil {
		return err
	}
	legacyViewports.Store(path, c.Global.Viewport)
	return nil
}

// One instance per connection. Revisions are unique across instances but
// authorize a compare-and-swap only against this connection's own history.
type viewportService struct {
	key     peerPrefsKey
	err     error
	mu      sync.Mutex
	history [8]viewportSnapshot
	next    int
}

var viewportRevision atomic.Uint64

func newViewportService(dir, peer string) *viewportService {
	s := new(viewportService)
	if peer == "" {
		s.key.path, s.err = prefsStorePath(dir)
	} else {
		s.key, s.err = peerPrefsFor(dir, peer)
	}
	return s
}

func (s *viewportService) snapshot(c prefs.Config) viewportSnapshot {
	return viewportSnapshot{
		Global:    c.Global.Viewport,
		Override:  c.Peers[s.key.id].Viewport,
		Effective: c.ForPeer(s.key.id).Viewport,
	}
}

func (v viewportSnapshot) matches(other viewportSnapshot) bool {
	return reflect.DeepEqual(v.Global, other.Global) && reflect.DeepEqual(v.Override, other.Override)
}

func (s *viewportService) issue(snap viewportSnapshot) viewportSnapshot {
	previous := s.history[(s.next+len(s.history)-1)%len(s.history)]
	if previous.Revision != 0 && previous.matches(snap) {
		return previous.clone()
	}
	snap.Revision = viewportRevision.Add(1)
	s.history[s.next] = snap
	s.next = (s.next + 1) % len(s.history)
	return snap.clone()
}

func copyViewportField[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

// Snapshot recipients must not be able to mutate issued baselines.
func (v viewportSnapshot) clone() viewportSnapshot {
	v.Global.SavedWindowRect = copyViewportField(v.Global.SavedWindowRect)
	v.Effective.SavedWindowRect = copyViewportField(v.Effective.SavedWindowRect)
	o := &v.Override
	o.ScaleMode = copyViewportField(o.ScaleMode)
	o.DefaultWindowed = copyViewportField(o.DefaultWindowed)
	o.EdgePanEnabled = copyViewportField(o.EdgePanEnabled)
	o.RememberWindowBounds = copyViewportField(o.RememberWindowBounds)
	o.SavedWindowRect = copyViewportField(o.SavedWindowRect)
	return v
}

func (s *viewportService) readViewport() (viewportSnapshot, error) {
	if s.err != nil {
		return viewportSnapshot{}, s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var snapshot viewportSnapshot
	err := withLockedPrefs(s.key.path, nil, func(store *lockedPrefs) error {
		snapshot = s.issue(s.snapshot(store.config))
		return nil
	})
	return snapshot, err
}

func (s *viewportService) updateViewport(scope viewportScope, expectedRevision uint64, patch viewportPatch, allowed func() bool) (viewportSnapshot, error) {
	if s.err != nil {
		return viewportSnapshot{}, s.err
	}
	peer := ""
	switch scope {
	case viewportScopeGlobal:
	case viewportScopePeer:
		peer = s.key.id
		if peer == "" {
			return viewportSnapshot{}, errViewportInvalid
		}
	default:
		return viewportSnapshot{}, errViewportInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var snapshot viewportSnapshot
	err := withLockedPrefs(s.key.path, allowed, func(store *lockedPrefs) error {
		var baseline viewportSnapshot
		for _, candidate := range s.history {
			if candidate.Revision == expectedRevision {
				baseline = candidate
				break
			}
		}
		current := s.snapshot(store.config)
		if baseline.Revision == 0 || !baseline.matches(current) {
			snapshot = s.issue(current)
			return errViewportConflict
		}
		if store.missing {
			if err := store.importLegacy(s.key.id, "viewport"); err != nil {
				return err
			}
		}
		c := &store.config
		if err := patch.ApplyTo(c, peer); err != nil {
			return err
		}
		candidate := s.snapshot(*c)
		if err := c.Validate(); err != nil {
			return err
		}
		if err := writePreferenceJSONIf(store.path, ".prefs-*", c, allowed); err != nil {
			return err
		}
		snapshot = s.issue(candidate)
		return nil
	})
	return snapshot, err
}
