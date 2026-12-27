package winsecurestore

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const maxPayload = 64 << 20

func readHandle(obj *object, limit int) ([]byte, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(obj.h, &info); err != nil {
		return nil, err
	}
	if info.FileSizeHigh != 0 || uint64(info.FileSizeLow) > uint64(limit) {
		return nil, ErrUntrusted
	}
	buf := make([]byte, int(info.FileSizeLow))
	var n uint32
	if err := windows.ReadFile(obj.h, buf, &n, nil); err != nil {
		return nil, err
	}
	if n != info.FileSizeLow {
		return nil, io.ErrUnexpectedEOF
	}
	if err := windows.GetFileInformationByHandle(obj.h, &info); err != nil {
		return nil, err
	}
	if info.FileSizeHigh != 0 || info.FileSizeLow != n {
		return nil, ErrUntrusted
	}
	return buf, nil
}

func readFile(dir *object, name string, limit int, expected *ObjectIdentity) ([]byte, error) {
	obj, err := machineChild(dir, name, File, fileRead, false, expected)
	if err != nil {
		return nil, err
	}
	data, err := readHandle(obj, limit)
	if err = errors.Join(err, obj.recheck(), obj.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

// FILE_RENAME_INFORMATION with bounded inline UTF-16 storage. Keep both the
// source file and destination directory pinned, without re-resolving paths.
type renameInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [256]uint16
}

func renameRelative(h, parent windows.Handle, name string, replace bool) error {
	var info renameInformation
	w, err := windows.UTF16FromString(name)
	if err != nil || len(w) > len(info.FileName) || !filepathLeaf(name) {
		return fs.ErrInvalid
	}
	if replace {
		info.ReplaceIfExists = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	info.RootDirectory = parent
	info.FileNameLength = uint32(copy(info.FileName[:], w[:len(w)-1]) * 2)
	length := uint32(unsafe.Offsetof(info.FileName)) + info.FileNameLength
	var status windows.IO_STATUS_BLOCK
	return ntError(windows.NtSetInformationFile(h, &status, (*byte)(unsafe.Pointer(&info)), length, windows.FileRenameInformation))
}

func writeAndFlush(h windows.Handle, data []byte) error {
	var n uint32
	if err := windows.WriteFile(h, data, &n, nil); err != nil {
		return err
	}
	if int(n) != len(data) {
		return io.ErrShortWrite
	}
	return windows.FlushFileBuffers(h)
}

// The caller holds the state writer lock (or exclusive bootstrap). Failures
// after the rename are ambiguous: only a verified recovery read can resolve
// them. Never replace CURRENT with the previous bytes as error handling.
func publish(dir *object, name string, data []byte, replace bool) (err error) {
	if len(data) == 0 || len(data) > maxPayload {
		return fs.ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp, err := machineChild(dir, "staging-"+hex.EncodeToString(nonce[:]), File, fileWrite|windows.DELETE, true, nil)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			err = errors.Join(err, markForDeletion(tmp.h))
		}
		err = errors.Join(err, tmp.Close())
	}()
	if err = writeAndFlush(tmp.h, data); err != nil {
		return err
	}
	if err = errors.Join(tmp.recheck(), dir.recheck()); err != nil {
		return err
	}
	if err = renameRelative(tmp.h, dir.h, name, replace); err != nil {
		return err
	}
	renamed = true
	if err = errors.Join(windows.FlushFileBuffers(tmp.h), tmp.recheck(), tmp.Close()); err != nil {
		return err
	}
	got, err := readFile(dir, name, len(data), &tmp.id)
	if err != nil || !bytes.Equal(got, data) {
		return errors.Join(ErrUntrusted, err)
	}
	return nil
}

// ReadSignalFile is a read-only standalone load. A failed open of an unsafe
// object must never be folded into "file absent" by a caller.
func ReadSignalFile(dir, name string, limit int) ([]byte, error) {
	f, err := userSignals()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := f.pinUser(dir, false)
	if err != nil {
		return nil, err
	}
	return f.read(p, name, limit)
}

// ReadSignalFile uses the protected installation binding, even for V1 reads.
func (s *Store) ReadSignalFile(name string, limit int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.directory(signalRoot)
	if err != nil {
		return nil, err
	}
	if validHex(name, 64) {
		dir, err = ntChild(dir, "signal-secrets", Directory, dirRead, sharePinned, nil)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
	}
	return (&SignalFiles{}).read(dir, name, limit)
}

func (f *SignalFiles) verify(dir *object) error {
	if f.closed {
		return fs.ErrClosed
	}
	if f.lock != nil {
		if err := f.check(f.lock.file); err != nil {
			return err
		}
	}
	if f.store != nil {
		f.store.mu.Lock()
		_, err := f.store.directory(signalRoot)
		f.store.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return f.check(dir)
}

// Remember absence too: neither disappearance nor replacement of a previously
// observed object may authorize a blind overwrite, GC or legacy fallback.
func (f *SignalFiles) open(dir *object, name string, access, share uint32) (*object, error) {
	if err := f.verify(dir); err != nil {
		return nil, err
	}
	o, err := ntChild(dir, name, File, access, share, nil)
	var id ObjectIdentity
	if err == nil {
		if err := f.check(o); err != nil {
			return nil, errors.Join(err, o.Close())
		}
		id = o.id
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if f.seen != nil {
		if want, ok := f.seen[name]; ok && want != id {
			if o != nil {
				o.Close()
			}
			return nil, ErrUntrusted
		}
		f.seen[name] = id
	}
	return o, err
}

func (f *SignalFiles) read(dir *object, name string, limit int) ([]byte, error) {
	if limit <= 0 || limit > maxPayload || !slices.Contains(signalNames[:], name) && !validHex(name, 64) {
		return nil, fs.ErrInvalid
	}
	o, err := f.open(dir, name, fileRead, windows.FILE_SHARE_READ)
	if err != nil {
		return nil, err
	}
	data, err := readHandle(o, limit)
	if err = errors.Join(err, f.check(o), o.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

func (f *SignalFiles) Read(name string, limit int) ([]byte, error) {
	if !slices.Contains(signalNames[:], name) {
		return nil, fs.ErrInvalid
	}
	return f.read(f.dir, name, limit)
}

func (f *SignalFiles) ReadSecret(ref string, limit int) ([]byte, error) {
	if !validHex(ref, 64) {
		return nil, fs.ErrInvalid
	}
	return f.read(f.secrets, ref, limit)
}

// Resolve only the already pinned directory. Use a volume GUID to avoid
// re-resolving the caller's drive mapping when MoveFileExW requires paths.
func signalDirectoryPath(dir *object) (string, error) {
	var buf [32768]uint16
	const volumeNameGUID = 1
	n, err := windows.GetFinalPathNameByHandle(dir.h, &buf[0], uint32(len(buf)), volumeNameGUID)
	if err != nil || n == 0 || int(n) >= len(buf) {
		return "", errors.Join(ErrUntrusted, err)
	}
	return windows.UTF16ToString(buf[:n]), nil
}

func (f *SignalFiles) verifyBytes(dir *object, name string, id ObjectIdentity, data []byte) error {
	f.seen[name] = id
	got, err := f.read(dir, name, len(data))
	defer clear(got)
	if err != nil || !bytes.Equal(got, data) {
		return errors.Join(ErrUntrusted, err)
	}
	return nil
}

// FILE_BASIC_INFO addresses the exact staged object, never a reopened path.
func signalAttributes(h windows.Handle, attributes uint32) error {
	info := struct {
		times      [4]int64
		attributes uint32
		padding    uint32
	}{attributes: attributes}
	return windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
}

// Publish uses a synchronized sibling and a write-through rename. A failure
// after the rename is ambiguous: leave the journal for the recovery reader.
func (f *SignalFiles) Publish(name string, data []byte, replace bool) (err error) {
	if !slices.Contains(signalNames[:], name) || len(data) == 0 || len(data) > maxPayload {
		return fs.ErrInvalid
	}
	if name == signalSnapshot && replace {
		return fs.ErrExist
	}
	if err := f.verify(f.dir); err != nil {
		return err
	}
	base, err := signalDirectoryPath(f.dir)
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	stage := "signal-staging-" + hex.EncodeToString(nonce[:])
	src, err := windows.UTF16PtrFromString(filepath.Join(base, stage))
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(filepath.Join(base, name))
	if err != nil {
		return err
	}
	tmp, err := f.create(f.dir, stage, File, fileWrite|windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			if name == signalSnapshot {
				err = errors.Join(err, signalAttributes(tmp.h, windows.FILE_ATTRIBUTE_NORMAL))
			}
			err = errors.Join(err, markForDeletion(tmp.h))
		}
		err = errors.Join(err, tmp.Close())
	}()
	if err := writeAndFlush(tmp.h, data); err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	old, err := f.open(f.dir, name, fileRead, windows.FILE_SHARE_READ)
	if err == nil {
		if err := old.Close(); err != nil {
			return err
		}
		if !replace {
			return fs.ErrExist
		}
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := f.check(tmp); err != nil {
		return err
	}
	if name == signalSnapshot {
		// Set read-only before publishing. A forced exit immediately after
		// the rename must still leave a fully protected downgrade snapshot.
		if err := signalAttributes(tmp.h, windows.FILE_ATTRIBUTE_READONLY); err != nil {
			return err
		}
		if err := windows.FlushFileBuffers(tmp.h); err != nil {
			return err
		}
	}
	if err := windows.MoveFileEx(src, dst, flags); err != nil {
		return err
	}
	renamed = true
	if err := errors.Join(windows.FlushFileBuffers(tmp.h), f.check(tmp), tmp.Close()); err != nil {
		return err
	}
	return f.verifyBytes(f.dir, name, tmp.id, data)
}

// CreateSecret is exclusive even when an existing ciphertext is identical.
func (f *SignalFiles) CreateSecret(ref string, data []byte) error {
	if !validHex(ref, 64) || len(data) == 0 || len(data) > maxPayload {
		return fs.ErrInvalid
	}
	if err := f.verify(f.secrets); err != nil {
		return err
	}
	o, err := f.create(f.secrets, ref, File, fileWrite|windows.DELETE, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(writeAndFlush(o.h, data), f.check(o)); err != nil {
		return errors.Join(err, markForDeletion(o.h), o.Close())
	}
	if err := o.Close(); err != nil {
		return err
	}
	return f.verifyBytes(f.secrets, ref, o.id, data)
}

// Secrets returns only credential-shaped names, using creation times from
// verified handles. Enumeration itself supplies no authority for deletion.
func (f *SignalFiles) Secrets() (map[string]time.Time, error) {
	if err := f.verify(f.secrets); err != nil {
		return nil, err
	}
	base, err := signalDirectoryPath(f.secrets)
	if err != nil {
		return nil, err
	}
	items, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	created := make(map[string]time.Time)
	ids := make(map[string]ObjectIdentity)
	for _, item := range items {
		ref := item.Name()
		if !validHex(ref, 64) {
			continue
		}
		o, err := f.open(f.secrets, ref, fileRead, windows.FILE_SHARE_READ)
		if err != nil {
			return nil, err
		}
		var info windows.ByHandleFileInformation
		if err := errors.Join(windows.GetFileInformationByHandle(o.h, &info), f.check(o), o.Close()); err != nil {
			return nil, err
		}
		created[ref] = time.Unix(0, info.CreationTime.Nanoseconds())
		ids[ref] = o.id
	}
	f.listed = ids
	return created, nil
}

func (f *SignalFiles) remove(dir *object, name string) error {
	o, err := f.open(dir, name, fileRead|windows.DELETE, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(markForDeletion(o.h), o.Close()); err != nil {
		return err
	}
	f.seen[name] = ObjectIdentity{}
	return nil
}

func (f *SignalFiles) Remove(name string) error {
	if name != signalJournal {
		return fs.ErrInvalid
	}
	return f.remove(f.dir, name)
}

func (f *SignalFiles) RemoveSecret(ref string) error {
	id, ok := f.listed[ref]
	if !ok || id != f.seen[ref] {
		return fs.ErrInvalid
	}
	return f.remove(f.secrets, ref)
}

// RetireSecret unpublishes a legacy user's reference without deleting its
// ciphertext. Only cold-start collection may reclaim the renamed file.
func (f *SignalFiles) RetireSecret(ref, retired string) error {
	if f.store != nil || !validHex(ref, 64) || !validHex(retired, 64) {
		return fs.ErrInvalid
	}
	o, err := f.open(f.secrets, ref, fileRead|windows.DELETE, 0)
	if err != nil {
		return err
	}
	defer o.Close()
	if err = renameRelative(o.h, f.secrets.h, retired, false); err != nil {
		return err
	}
	f.seen[ref], f.seen[retired] = ObjectIdentity{}, o.id
	return f.check(o)
}
