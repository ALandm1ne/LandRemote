package winsecurestore

import (
	"errors"
	"io"
	"io/fs"
	"slices"

	"golang.org/x/sys/windows"

	"landremote/internal/managedstate"
)

// LegacyDomain is a protected preflight entry. An alias must resolve to
// the recorded parent and file; comparing normalized path text is inadequate.
type LegacyDomain struct {
	Directory string
	Parent    FileIdentity
	Lock      FileIdentity
}

func pinLegacyFile(dir *object, name string, want FileIdentity, access uint32) (*object, error) {
	// Share zero catches an existing read handle even when no byte is
	// locked. ACL tightening and successful byte locks alone prove nothing
	// about old handles, process exit, pending I/O or possible reentry.
	f, err := ntChild(dir, name, File, access, 0, nil)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, errors.Join(ErrBusy, err)
	}
	if err != nil {
		return nil, err
	}
	if f.id.File != want {
		f.Close()
		return nil, ErrUntrusted
	}
	return f, nil
}

func (m *Maintenance) pinLegacyDomains(legacy []LegacyDomain) error {
	ordered := slices.Clone(legacy)
	slices.SortFunc(ordered, func(a, b LegacyDomain) int { return a.Lock.compare(b.Lock) })
	seen := make(map[FileIdentity]bool)
	for _, l := range m.domains {
		seen[l.file.id.File] = true
	}
	for _, domain := range ordered {
		p, err := pinTrusted(domain.Directory)
		if err != nil {
			return err
		}
		if p.last().id.File != domain.Parent {
			p.close()
			return ErrUntrusted
		}
		// Check the actual alias even when the identity is already held.
		if seen[domain.Lock] {
			f, err := ntChild(p.last(), string(ActivityLock), File, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, sharePinned, nil)
			if err != nil {
				p.close()
				return err
			}
			err = errors.Join(f.Close(), p.close())
			if err != nil || f.id.File != domain.Lock {
				return errors.Join(ErrUntrusted, err)
			}
			continue
		}
		f, err := pinLegacyFile(p.last(), string(ActivityLock), domain.Lock, fileWrite)
		if err != nil {
			p.close()
			return err
		}
		if err := verifyParentOwner(f.h); err != nil {
			return errors.Join(err, f.Close(), p.close())
		}
		m.domains = append(m.domains, &byteLock{file: f, parents: p})
		seen[domain.Lock] = true
	}
	return nil
}

// Mark the exact open object for deletion; never unlink a name after
// releasing its pin. This is never used to clear a coordination lock.
func markForDeletion(h windows.Handle) error {
	var status windows.IO_STATUS_BLOCK
	remove := byte(1)
	return ntError(windows.NtSetInformationFile(h, &status, &remove, 1, windows.FileDispositionInformation))
}

type sourceKey struct {
	parent FileIdentity
	name   string
}

func (m *Maintenance) legacyParent(parent FileIdentity) *object {
	for _, l := range m.domains {
		if len(l.parents) > 0 && l.parents.last().id.File == parent {
			return l.parents.last()
		}
	}
	return nil
}

// ReadLegacy holds a non-shareable read handle for each approved source
// until retirement or fence closure. Repeated reads start at byte zero of
// the same object. Nothing from a parsed configuration is opened here.
func (m *Maintenance) ReadLegacy(parent FileIdentity, name string, id FileIdentity) (managedstate.SourceFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var zero managedstate.SourceFile
	dir := m.legacyParent(parent)
	if !m.active || dir == nil {
		return zero, ErrUntrusted
	}
	limit := managedstate.AssetLimit(name)
	if limit == 0 {
		return zero, managedstate.ErrUnknownAsset
	}
	key := sourceKey{parent, name}
	f := m.sources[key]
	if f == nil {
		var err error
		f, err = pinLegacyFile(dir, name, id, fileRead)
		if err != nil {
			return zero, err
		}
		m.sources[key] = f
	}
	if f.id.File != id {
		return zero, ErrUntrusted
	}
	if err := verifyParentOwner(f.h); err != nil {
		return zero, err
	}
	sizes := make([]managedstate.AssetSize, 0, len(m.sources))
	for k, obj := range m.sources {
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(obj.h, &info); err != nil {
			return zero, err
		}
		sizes = append(sizes, managedstate.AssetSize{Name: k.name, Size: uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)})
	}
	if err := managedstate.ValidateBatch(sizes); err != nil {
		return zero, err
	}
	if _, err := windows.Seek(f.h, 0, io.SeekStart); err != nil {
		return zero, err
	}
	data, err := readHandle(f, limit)
	if err != nil {
		return zero, err
	}
	got, err := identify(f.h, File)
	if err != nil || got != f.id {
		return zero, errors.Join(ErrUntrusted, err)
	}
	return managedstate.SourceFile{Identity: id.ManagedIdentity(), Data: data}, nil
}

// RetireLegacy retires only approved sensitive copies in a fenced source
// directory, after the caller has verified commit and service binding. Other
// materials (including unknown files and recovery journals) stay for repair.
func (m *Maintenance) RetireLegacy(parent FileIdentity, name string, id FileIdentity, sha256 string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active || !validHex(sha256, 64) {
		return fs.ErrInvalid
	}
	switch name {
	case "device-key.json", "paired-peers.json", "pairing-policy.json", "signal-config.json", "signal-profiles.json":
	default:
		return fs.ErrInvalid
	}
	dir := m.legacyParent(parent)
	key := sourceKey{parent, name}
	src := m.sources[key]
	if dir == nil || src == nil || src.id.File != id {
		return ErrUntrusted
	}
	if err := src.Close(); err != nil {
		return err
	}
	delete(m.sources, key)
	f, err := pinLegacyFile(dir, name, id, fileRead|windows.DELETE)
	if err != nil {
		return err
	}
	if err := verifyParentOwner(f.h); err != nil {
		return errors.Join(err, f.Close())
	}
	data, err := readHandle(f, managedstate.AssetLimit(name))
	if err != nil || digest(data) != sha256 {
		return errors.Join(ErrUntrusted, err, f.Close())
	}
	got, err := identify(f.h, File)
	if err != nil || got != f.id {
		return errors.Join(ErrUntrusted, err, f.Close())
	}
	return errors.Join(markForDeletion(f.h), f.Close())
}
