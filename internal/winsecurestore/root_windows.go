// Package winsecurestore owns machine-state handles and coordination locks.
// It is used only by the verified service or an authorized installer/recovery
// process. Token, approval and SCM policy belong to their respective callers.
package winsecurestore

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
)

const (
	serviceRoot = "LandRemoteService"
	coordRoot   = "LandRemoteCoord"
)

// Binding is persisted by the installer in its protected transaction.
// Never rediscover the trusted lock domain by accepting existing names.
type Binding struct {
	InstallationID string                    `json:"installation_id"`
	CreatedAtUnix  int64                     `json:"created_at_unix"`
	Origin         string                    `json:"origin"`
	Parent         FileIdentity              `json:"parent"`
	Objects        map[string]ObjectIdentity `json:"objects"`
}

type Store struct {
	mu      sync.Mutex
	pinned  pins
	dirs    map[string]*object
	binding Binding
	leases  int
}

func (s *Store) Binding() Binding {
	b := s.binding
	b.Objects = maps.Clone(b.Objects)
	return b
}

// CreateStore is for approved fresh installation only. An existing legacy
// deployment needs a cutover fence first. A partial result is never adopted
// on a subsequent attempt. Keep the intent closed for offline recovery.
func CreateStore(installationID string) (*Store, error) {
	return createStore(installationID, "fresh")
}

// CreateReplacement requires the old domains to remain fenced. Retain this
// maintenance guard until the new store has acquired its own maintenance
// guard, committed CURRENT, and retirement and reconciliation have finished.
func (m *Maintenance) CreateReplacement(installationID string) (*Store, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active || m.install != nil || len(m.domains) == 0 {
		return nil, ErrUntrusted
	}
	return createStore(installationID, "legacy-import")
}

func createStore(installationID, origin string) (*Store, error) {
	return openStore(Binding{InstallationID: installationID, CreatedAtUnix: time.Now().Unix(), Origin: origin}, true)
}

// OpenStore reopens only the exact objects bound by the protected installation.
func OpenStore(binding Binding) (*Store, error) { return openStore(binding, false) }

func openStore(binding Binding, create bool) (*Store, error) {
	if !validID(binding.InstallationID) || binding.CreatedAtUnix <= 0 ||
		(binding.Origin != "fresh" && binding.Origin != "legacy-import") {
		return nil, fs.ErrInvalid
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return nil, err
	}
	p, err := pinTrusted(base)
	if err != nil {
		return nil, err
	}
	return bindStore(p, binding, create)
}

func bindStore(p pins, expected Binding, create bool) (*Store, error) {
	s := &Store{
		pinned: p, dirs: map[string]*object{"": p.last()},
		binding: Binding{InstallationID: expected.InstallationID, CreatedAtUnix: expected.CreatedAtUnix,
			Origin: expected.Origin, Parent: p.last().id.File, Objects: make(map[string]ObjectIdentity)},
	}
	complete := false
	defer func() {
		if !complete {
			s.Close()
		}
	}()
	if !create && expected.Parent != s.binding.Parent {
		return nil, ErrUntrusted
	}
	coord := coordRoot + "/" + expected.InstallationID
	for _, dir := range []string{
		serviceRoot, coordRoot, coord,
		serviceRoot + "/state", serviceRoot + "/state/runtime", serviceRoot + "/state/objects",
		serviceRoot + "/state/generations", serviceRoot + "/state/transactions", serviceRoot + "/state/recovery",
		serviceRoot + "/state/migration", serviceRoot + "/state/quarantine", serviceRoot + "/updates",
		serviceRoot + "/signaling", serviceRoot + "/release-trust", serviceRoot + "/display", serviceRoot + "/audio",
	} {
		parent, name := splitKey(dir)
		var check *ObjectIdentity
		if !create {
			want := expected.Objects[dir]
			check = &want
		}
		obj, err := machineChild(s.dirs[parent], name, Directory, dirRead, create, check)
		if err != nil {
			return nil, fmt.Errorf("machine directory %s: %w", name, err)
		}
		s.pinned = append(s.pinned, obj)
		s.dirs[dir], s.binding.Objects[dir] = obj, obj.id
	}
	for _, purpose := range lockNames {
		key := s.lockKey(purpose)
		parent, name := splitKey(key)
		var check *ObjectIdentity
		if !create {
			want := expected.Objects[key]
			check = &want
		}
		obj, err := machineChild(s.dirs[parent], name, MachineLock, fileWrite, create, check)
		if err != nil {
			return nil, fmt.Errorf("machine lock %s: %w", name, err)
		}
		s.binding.Objects[key] = obj.id
		if err := obj.Close(); err != nil {
			return nil, err
		}
	}
	if !create && !maps.Equal(s.binding.Objects, expected.Objects) {
		return nil, ErrUntrusted
	}
	if err := s.checkRoot(create); err != nil {
		return nil, err
	}
	complete = true
	return s, nil
}

func (s *Store) rootMetadata() managedstate.RootMetadata {
	return managedstate.RootMetadata{
		Schema: managedstate.Schema, LayoutVersion: managedstate.LayoutVersion, MinimumReader: managedstate.MinimumReader,
		InstallationID: s.binding.InstallationID, CreatedAtUnix: s.binding.CreatedAtUnix, Origin: s.binding.Origin,
		RootIdentity: s.dirs[serviceRoot].id.File.ManagedIdentity(),
	}
}

func (s *Store) checkRoot(create bool) error {
	dir := s.dirs[serviceRoot]
	expected := s.rootMetadata()
	if create {
		raw, err := json.Marshal(expected, json.Deterministic(true))
		if err != nil {
			return err
		}
		if err := publish(dir, "root.json", raw, false); err != nil {
			return err
		}
	}
	raw, err := readFile(dir, "root.json", 64<<10, nil)
	if err != nil {
		return err
	}
	got, err := managedstate.DecodeRoot(raw, expected.InstallationID, expected.RootIdentity)
	if err != nil {
		return err
	}
	if got != expected {
		return ErrUntrusted
	}
	return nil
}

func splitKey(key string) (string, string) {
	pos := strings.LastIndexByte(key, '/')
	return key[:max(0, pos)], key[pos+1:]
}

// Each operation rechecks its pinned ancestry before touching the leaf.
func (s *Store) directory(key string) (*object, error) {
	if s.pinned == nil {
		return nil, fs.ErrClosed
	}
	for k := key; k != ""; {
		if err := s.dirs[k].recheck(); err != nil {
			return nil, err
		}
		k, _ = splitKey(k)
	}
	return s.dirs[key], nil
}

// Close refuses to unpin ancestors while any lease still references them.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leases != 0 {
		return ErrBusy
	}
	err := s.pinned.close()
	s.pinned, s.dirs = nil, nil
	return err
}

var ErrBusy = errors.New("machine lock busy")
