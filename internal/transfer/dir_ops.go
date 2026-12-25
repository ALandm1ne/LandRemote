package transfer

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const (
	MaxDirPageSize = 128
	MaxDirEntries  = 10000 // maximum names scanned per list, move or recursive delete
)

// DirService serializes operations within an authorized root. Construct it in
// the user's filesystem context and close it when the grant ends.
type DirService struct {
	mu   sync.Mutex
	jail *JailRoot
}

func NewDirService(root string) (*DirService, error) {
	j, err := NewJailRoot(root)
	if err != nil {
		return nil, err
	}
	return &DirService{jail: j}, nil
}

func (s *DirService) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jail.Close()
}

func dirError(err error) DirErrorCode {
	var code DirErrorCode
	switch {
	case errors.As(err, &code):
		return code
	case errors.Is(err, os.ErrNotExist):
		return ErrNotFound
	case errors.Is(err, os.ErrExist):
		return ErrAlreadyExists
	case errors.Is(err, os.ErrPermission), errors.Is(err, os.ErrClosed):
		return ErrPermissionDenied
	default:
		return ErrDirIO
	}
}

// Do runs one local or decoded request. Failures never include partial results.
func (s *DirService) Do(q DirRequest) DirResponse { return s.do(q, "") }

func (s *DirService) do(q DirRequest, drive string) DirResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := DirResponse{RequestID: q.RequestID}
	if !q.valid() {
		r.Error = ErrInvalidRequest
		return r
	}
	path, err := s.jail.resolve(q.Path, q.Op == DirList)
	if err != nil {
		r.Error = dirError(err)
		return r
	}
	switch q.Op {
	case DirList:
		err = s.list(path, q, &r, s.jail.fs.Lstat)
	case DirMkdir:
		if q.Parents {
			err = s.jail.fs.MkdirAll(filepath.Dir(path), 0700)
		}
		if err == nil {
			err = s.jail.fs.Mkdir(path, 0700)
		}
	case DirRename:
		err = s.rename(path, q, &r, drive)
	case DirDelete:
		err = s.remove(path, q.Recursive)
	}
	if err != nil {
		return DirResponse{RequestID: q.RequestID, Error: dirError(err)}
	}
	return r
}

// Read one name beyond the budget to distinguish an exact fit from overflow.
func (s *DirService) names(path string, budget int) ([]string, error) {
	f, err := s.jail.fs.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var names []string
	for len(names) <= budget {
		batch, err := f.Readdirnames(budget + 1 - len(names))
		names = append(names, batch...)
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, ErrLimitExceeded
}

// Only individual child metadata may be skipped. Never mask errors from
// resolving, opening or enumerating the directory itself.
func skipUnreadableDirEntry(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || inaccessibleEntry(err)
}

func (s *DirService) list(path string, q DirRequest, r *DirResponse, statChild func(string) (os.FileInfo, error)) error {
	if q.Offset < 0 || q.Offset >= MaxDirEntries || q.Limit < 0 {
		return ErrLimitExceeded
	}
	dir, err := s.jail.fs.Lstat(path)
	if err != nil {
		return err
	}
	if !dir.IsDir() || unsafeLink(dir) {
		return ErrInvalidName
	}
	names, err := s.names(path, MaxDirEntries)
	if err != nil {
		return err
	}
	slices.Sort(names)
	return listPage(q, r, len(names), func(i int) (DirEntry, error) {
		name := names[i]
		if isReservedName(name) || ValidateFileName(name) != nil {
			return DirEntry{}, nil
		}
		info, err := statChild(filepath.Join(path, name))
		if err != nil && skipUnreadableDirEntry(err) {
			return DirEntry{}, nil
		}
		if err != nil {
			return DirEntry{}, err
		}
		if unsafeLink(info) || (!info.IsDir() && !info.Mode().IsRegular()) {
			return DirEntry{}, nil
		}
		return DirEntry{
			Name: name, IsDir: info.IsDir(), Size: info.Size(),
			ModTime: info.ModTime().UTC(), ReadOnly: info.Mode().Perm()&0222 == 0,
		}, nil
	})
}

func listPage(q DirRequest, r *DirResponse, count int, read func(int) (DirEntry, error)) error {
	if q.Offset < 0 || q.Offset >= MaxDirEntries || q.Limit < 0 {
		return ErrLimitExceeded
	}
	limit := q.Limit
	if limit == 0 || limit > MaxDirPageSize {
		limit = MaxDirPageSize
	}
	// Account for escaping (e.g. '&' expands to six bytes) and leave room for
	// the JSON envelope {"entries":[...],"nextOffset":10000}.
	budget := MaxWireMessageBytes - header - 64
	for i := q.Offset; i < count; i++ {
		entry, err := read(i)
		if err != nil {
			return err
		}
		if entry.Name == "" {
			continue
		}
		b, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		budget -= len(b) + 1
		if len(r.Entries) == limit || budget < 0 {
			r.NextOffset = i
			break
		}
		r.Entries = append(r.Entries, entry)
	}
	return nil
}

// Reject special files even on systems that would allow unlinking them.
func (s *DirService) checkedItem(path string) (os.FileInfo, error) {
	info, err := s.jail.fs.Lstat(path)
	if err != nil {
		return nil, err
	}
	if unsafeLink(info) {
		return nil, ErrPathOutsideRoot
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, ErrPermissionDenied
	}
	return info, nil
}

func (s *DirService) rename(from string, q DirRequest, r *DirResponse, drive string) error {
	to, err := s.jail.resolve(q.Destination, false)
	if err != nil {
		return err
	}
	src, err := s.checkedItem(from)
	if err != nil {
		return err
	}
	if from == to {
		return ErrAlreadyExists
	}
	to, r.Skipped, r.Renamed, err = ResolveDestinationPath(
		filepath.Dir(to), filepath.Base(to), q.ConflictPolicy, s.jail.exists)
	if err != nil {
		return err
	}
	if _, err := cleanRelative(to, false); err != nil {
		return err
	}
	r.Path = ManagerPath{Drive: drive, Rel: filepath.ToSlash(to)}.String()
	if len(r.Path) > 4096 {
		return ErrLimitExceeded
	}
	// A collision suffix or JSON escaping may push the reply past the cap.
	// Check before making an irreversible change.
	if b, err := json.Marshal(r); err != nil || len(b) > MaxWireMessageBytes-header {
		return ErrLimitExceeded
	}
	if r.Skipped {
		return nil
	}
	overwrite := q.ConflictPolicy == ConflictOverwrite
	if overwrite {
		dst, err := s.checkedItem(to)
		if err == nil && (src.IsDir() || dst.IsDir()) {
			return ErrAlreadyExists
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if src.IsDir() {
		if _, err := s.preflight(from, true); err != nil {
			return err
		}
	}
	return s.jail.move(from, to, overwrite)
}

// Preflight the bounded tree before a move or deletion. A protected checkpoint
// or unsafe item anywhere in the subtree must block the entire operation.
func (s *DirService) preflight(path string, recursive bool) ([]string, error) {
	paths := []string{path}
	for i := 0; i < len(paths); i++ {
		info, err := s.checkedItem(paths[i])
		if err != nil {
			return nil, err
		}
		if !recursive || !info.IsDir() {
			continue
		}
		names, err := s.names(paths[i], MaxDirEntries-len(paths))
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if ValidateFileName(name) != nil {
				return nil, ErrInvalidName
			}
			child, err := cleanRelative(filepath.Join(paths[i], name), false)
			if err != nil {
				return nil, err
			}
			paths = append(paths, child)
		}
	}
	return paths, nil
}

func (s *DirService) remove(path string, recursive bool) error {
	paths, err := s.preflight(path, recursive)
	if err != nil {
		return err
	}
	// Remove only the checked names, children first. A new child will stop
	// its parent's removal.
	for i := len(paths) - 1; i >= 0; i-- {
		if err := s.jail.fs.Remove(paths[i]); err != nil {
			if errors.Is(err, os.ErrExist) { // ENOTEMPTY or ERROR_DIR_NOT_EMPTY
				return ErrNotEmpty
			}
			return err
		}
	}
	return nil
}
