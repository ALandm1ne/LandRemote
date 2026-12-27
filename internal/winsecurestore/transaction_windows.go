package winsecurestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	objects      = serviceRoot + "/state/objects"
	generations  = serviceRoot + "/state/generations"
	transactions = serviceRoot + "/state/transactions"
)

func validHex(id string, length int) bool {
	if len(id) != length || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validID(id string) bool {
	return validHex(id, 32) && id != "00000000000000000000000000000000"
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Serialize the read/compare/publish/readback cycle across processes.
func (s *Store) write(key string, update func(*object) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.directory(key)
	if err != nil {
		return err
	}
	lock, err := s.openLock(StateLock)
	if err != nil {
		return err
	}
	if err := lock.take(activeByte, true); err != nil {
		return errors.Join(err, lock.close())
	}
	return errors.Join(update(dir), lock.close())
}

func (s *Store) stage(key, id string, data []byte) error {
	if len(data) == 0 || len(data) > maxPayload || id != digest(data) {
		return fs.ErrInvalid
	}
	return s.write(key, func(dir *object) error {
		got, err := readFile(dir, id, maxPayload, nil)
		if errors.Is(err, fs.ErrNotExist) {
			return publish(dir, id, data, false)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(got, data) {
			return ErrUntrusted
		}
		return nil
	})
}

// StageObject and StageManifest are immutable and idempotent. The filename
// is the lowercase SHA-256 digest of the exact serialized content.
func (s *Store) StageObject(id string, data []byte) error {
	return s.stage(objects, id, data)
}

func (s *Store) StageManifest(id string, data []byte) error {
	return s.stage(generations, id, data)
}

func (s *Store) RecordTransaction(id string, data []byte) error {
	if !validID(id) {
		return fs.ErrInvalid
	}
	return s.write(transactions, func(dir *object) error {
		_, err := readFile(dir, id, maxPayload, nil)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return publish(dir, id, data, err == nil)
	})
}

var ErrConflict = errors.New("CURRENT changed")

// PublishCurrent is the only authorization commit point. A nil previous
// value means first installation, never an unconditional replacement.
func (s *Store) PublishCurrent(previous, next []byte) error {
	return s.write(serviceRoot, func(dir *object) error {
		got, err := readFile(dir, "CURRENT", maxPayload, nil)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if previous != nil {
				return ErrConflict
			}
		case err != nil:
			return err
		case previous == nil || !bytes.Equal(previous, got):
			return ErrConflict
		}
		return publish(dir, "CURRENT", next, previous != nil)
	})
}

const (
	signalRoot     = serviceRoot + "/signaling"
	signalLock     = "signal-profiles.lock"
	signalSnapshot = "signal-profiles.v1.last-good.json"
	signalJournal  = "signal-tx.journal"
)

var signalNames = [...]string{"signal-profiles.json", "signal-profiles.prev.json", signalSnapshot, signalJournal, "signal-config.json"}

// SignalFiles is one serialized signaling transaction. Managed transactions
// borrow the installation's bound directory. Standalone transactions pin the
// owner's state and credential directories separately (V1 may use LocalAppData).
// Only the runtime lease returned by HoldRuntime may outlive Close.
type SignalFiles struct {
	store        *Store
	user         *windows.SID
	dir, secrets *object
	pinned       pins
	lock         *byteLock
	seen         map[string]ObjectIdentity
	listed       map[string]ObjectIdentity
	mu           sync.Mutex
	closed       bool
	runtimeHeld  bool
}

func userSignals() (*SignalFiles, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return &SignalFiles{user: u.User.Sid}, nil
}

// Preserve V1 compatibility with inherited user-state ACLs. Do not trust
// caller-controlled owners, relax the B2 descriptor or rewrite inherited ACLs.
func (f *SignalFiles) check(o *object) error {
	if f.user == nil {
		return o.recheck()
	}
	id, err := identify(o.h, o.id.Kind)
	if err != nil || id != o.id {
		return errors.Join(ErrUntrusted, err)
	}
	sd, err := windows.GetSecurityInfo(o.h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !(owner.Equals(f.user) || trustedOwner(sd, true)) {
		return ErrUntrusted
	}
	return nil
}

func (f *SignalFiles) create(dir *object, name string, kind ObjectKind, access, share uint32) (*object, error) {
	var sd *windows.SECURITY_DESCRIPTOR
	var err error
	if f.user == nil {
		sd, err = creationDescriptor(kind)
	} else {
		flags := ""
		if kind == Directory {
			flags = "OICI"
		}
		sd, err = windows.SecurityDescriptorFromString("D:P(A;" + flags + ";FA;;;SY)(A;" + flags + ";FA;;;" + f.user.String() + ")")
	}
	if err != nil {
		return nil, err
	}
	o, err := ntChild(dir, name, kind, access, share, sd)
	if err != nil {
		return nil, err
	}
	if err := f.check(o); err != nil {
		return nil, errors.Join(err, o.Close())
	}
	return o, nil
}

// Open or exclusively create a directory or lock. A racing creator never
// authorizes us to skip the handle and ownership checks on the winner.
func (f *SignalFiles) ensure(dir *object, name string, kind ObjectKind) (*object, error) {
	access, share := uint32(dirRead), uint32(sharePinned)
	if kind == MachineLock {
		access, share = fileRead, windows.FILE_SHARE_READ
	}
	o, err := ntChild(dir, name, kind, access, share, nil)
	if errors.Is(err, fs.ErrNotExist) {
		o, err = f.create(dir, name, kind, access, share)
		if errors.Is(err, fs.ErrExist) {
			o, err = ntChild(dir, name, kind, access, share, nil)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := f.check(o); err != nil {
		return nil, errors.Join(err, o.Close())
	}
	return o, nil
}

// A traversable ancestor may deny READ_CONTROL or listing (e.g. the
// profile above %TEMP%). Resolve that prefix in a single no-reparse
// lookup from the last pinned ancestor. Never revert to following paths.
func pinSignalAncestor(parent *object, path string) (*object, error) {
	n, err := windows.NewNTUnicodeString(path)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: parent.h, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	err = windows.NtCreateFile(&h, dirRead, &attrs, &windows.IO_STATUS_BLOCK{}, nil, 0, sharePinned, windows.FILE_OPEN,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return nil, ntError(err)
	}
	id, err := identify(h, Directory)
	if err != nil || id.File.VolumeSerialNumber != parent.id.File.VolumeSerialNumber {
		return nil, errors.Join(ErrUntrusted, err, windows.CloseHandle(h))
	}
	return &object{h: h, id: id}, nil
}

func (f *SignalFiles) pinUser(path string, create bool) (*object, error) {
	if len(path) <= 3 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fs.ErrInvalid
	}
	// Pin existing ancestors without imposing private ACLs on %TEMP%, the
	// user profile or other pre-existing parents. Create only missing leaves.
	p, err := pinLocal(path[:3])
	if err != nil {
		return nil, err
	}
	f.pinned = append(f.pinned, p...)
	dir := p.last()
	first := 0
	parts := strings.Split(path[3:], "\\")
	for i, name := range parts {
		if !filepathLeaf(name) {
			return nil, fs.ErrInvalid
		}
		next, err := pinSignalAncestor(dir, strings.Join(parts[first:i+1], "\\"))
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && i < len(parts)-1 {
			continue
		}
		if first == i && create && errors.Is(err, fs.ErrNotExist) {
			next, err = f.ensure(dir, name, Directory)
		}
		if err != nil {
			return nil, fmt.Errorf("pin signal component %d: %w", i, err)
		}
		f.pinned = append(f.pinned, next)
		dir = next
		first = i + 1
	}
	return dir, f.check(dir)
}

// OpenSignalFiles opens a standalone user's transaction, creating private
// directories if absent. Use ReadSignalFile for side-effect-free loading.
func OpenSignalFiles(ctx context.Context, dir, secretsDir string) (*SignalFiles, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := userSignals()
	if err != nil {
		return nil, err
	}
	f.dir, err = f.pinUser(dir, true)
	if err == nil {
		f.secrets, err = f.pinUser(secretsDir, true)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f.acquire(ctx)
}

// OpenSignalFiles holds a Store lease, never its mutex, while waiting for
// the signaling writer. The existing B2 installation binding stays unchanged.
func (s *Store) OpenSignalFiles(ctx context.Context) (*SignalFiles, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	dir, err := s.directory(signalRoot)
	if err == nil {
		s.leases++
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f := &SignalFiles{dir: dir, store: s}
	f.secrets, err = f.ensure(dir, "signal-secrets", Directory)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	f.pinned = pins{f.secrets}
	return f.acquire(ctx)
}

func (f *SignalFiles) acquire(ctx context.Context) (_ *SignalFiles, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, f.Close())
		}
	}()
	if f.dir.id == f.secrets.id {
		return nil, ErrUntrusted
	}
	if err := f.inspect(); err != nil {
		return nil, err
	}
	o, err := f.ensure(f.dir, signalLock, MachineLock)
	if err != nil {
		return nil, err
	}
	f.lock = &byteLock{file: o}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := f.lock.take(0, true); !errors.Is(err, ErrBusy) {
			if err != nil {
				return nil, err
			}
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
	// A previous lock holder may have committed while we waited. Establish
	// the identity baseline for the caller's revision check under the lock.
	f.seen = make(map[string]ObjectIdentity)
	if err := f.inspect(); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *SignalFiles) inspect() error {
	for _, name := range signalNames {
		o, err := f.open(f.dir, name, fileRead, sharePinned|windows.FILE_SHARE_DELETE)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := o.Close(); err != nil {
			return err
		}
	}
	return nil
}

// Byte 0 serializes writers. Byte 1 protects live snapshots across processes.
// Admission and collection both occur under byte 0, excluding a check/use gap.
func (f *SignalFiles) HoldRuntime() (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, fs.ErrClosed
	}
	if err := f.lock.take(1, false); err != nil {
		return nil, err
	}
	f.runtimeHeld = true
	return sync.OnceFunc(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.runtimeHeld = false
		if f.closed {
			f.release()
		} else {
			f.lock.release(1)
		}
	}), nil
}

func (f *SignalFiles) NoRuntime() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.closed && f.lock.take(1, true) == nil && f.lock.release(1) == nil
}

func (f *SignalFiles) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if f.runtimeHeld {
		return f.lock.release(0)
	}
	return f.release()
}

func (f *SignalFiles) release() error {
	var err error
	if f.lock != nil {
		err = f.lock.close()
	}
	err = errors.Join(err, f.pinned.close())
	if s := f.store; s != nil {
		s.mu.Lock()
		s.leases--
		s.mu.Unlock()
	}
	return err
}
