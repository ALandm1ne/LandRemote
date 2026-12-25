package transfer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

const Computer = "computer"

// ManagerPath separates the drive selector from the path passed to a jail.
// An empty drive denotes the legacy profile namespace.
type ManagerPath struct{ Drive, Rel string }

func (p ManagerPath) String() string {
	if p.Drive == "" {
		return p.Rel
	}
	if p.Rel == "" {
		return p.Drive
	}
	return p.Drive + "/" + p.Rel
}

func (p ManagerPath) IsComputer() bool { return p.Drive == "" && p.Rel == Computer }

func driveName(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] == ':'
}

// ParseManagerPath validates before cleaning. Only multi-drive sessions
// reserve the virtual name "computer".
func ParseManagerPath(s string, allowRoot bool) (ManagerPath, error) {
	var p ManagerPath
	if len(s) > 4096 {
		return p, ErrLimitExceeded
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return p, ErrInvalidName
	}
	if len(s) >= 2 && s[1] == ':' {
		drive := strings.ToUpper(s[:2])
		if !driveName(drive) || len(s) > 2 && s[2] != '/' && s[2] != '\\' {
			return p, ErrPathOutsideRoot
		}
		p.Drive, s = drive, s[min(3, len(s)):]
	}
	rel, err := cleanRelative(s, allowRoot)
	if err != nil {
		return ManagerPath{}, err
	}
	if rel != "." {
		p.Rel = filepath.ToSlash(rel)
	}
	return p, nil
}

// DriveRoots is a snapshot of ready drives in the caller's user context.
// Never derive a filesystem root from an untrusted drive letter.
type DriveRoots map[string]string

func (d DriveRoots) Entries() []DirEntry {
	entries := make([]DirEntry, 0, len(d))
	for drive, root := range d {
		if driveName(drive) && root != "" {
			entries = append(entries, DirEntry{Name: drive, IsDir: true})
		}
	}
	slices.SortFunc(entries, func(a, b DirEntry) int { return strings.Compare(a.Name, b.Name) })
	return entries
}

func (d DriveRoots) Do(q DirRequest) DirResponse {
	fail := func(code DirErrorCode) DirResponse { return DirResponse{RequestID: q.RequestID, Error: code} }
	if !q.valid() {
		return fail(ErrInvalidRequest)
	}
	p, err := ParseManagerPath(q.Path, q.Op == DirList)
	if err != nil {
		return fail(dirError(err))
	}
	if p.IsComputer() {
		if q.Op != DirList {
			return fail(ErrPermissionDenied)
		}
		r := DirResponse{RequestID: q.RequestID}
		entries := d.Entries()
		if err := listPage(q, &r, len(entries), func(i int) (DirEntry, error) { return entries[i], nil }); err != nil {
			return fail(dirError(err))
		}
		return r
	}
	if p.Drive == "" || d[p.Drive] == "" {
		return fail(ErrPathOutsideRoot)
	}
	if q.Op == DirRename {
		to, err := ParseManagerPath(q.Destination, false)
		if err != nil {
			return fail(dirError(err))
		}
		if to.Drive != p.Drive {
			return fail(ErrPathOutsideRoot)
		}
		q.Destination = to.Rel
	}
	s, err := NewDirService(d[p.Drive])
	if err != nil {
		return fail(dirError(err))
	}
	defer s.Close()
	q.Path = p.Rel
	return s.do(q, p.Drive)
}

// OpenDirectory applies the same component and alias checks to local browsing.
func (j *JailRoot) OpenDirectory(rel string) (*os.File, error) {
	p, err := j.resolve(rel, true)
	if err != nil {
		return nil, err
	}
	return j.fs.Open(p)
}

// NewSubdirCheckpointStore pins a local download destination from its drive
// root. Only the requested basename is exposed to the remote sender.
func NewSubdirCheckpointStore(root, rel string) (*CheckpointStore, error) {
	j, err := NewJailRoot(root)
	if err != nil {
		return nil, err
	}
	defer j.Close()
	p, err := j.resolve(rel, true)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(j.fs.Name(), p))
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.Rel(j.fs.Name(), real)
	if err != nil || !filepath.IsLocal(canonical) {
		return nil, ErrPathOutsideRoot
	}
	if _, err := cleanRelative(canonical, true); err != nil {
		return nil, err
	}
	fs, err := j.fs.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	return &CheckpointStore{jail: &JailRoot{fs}}, nil
}
