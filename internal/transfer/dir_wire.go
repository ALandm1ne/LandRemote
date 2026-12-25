package transfer

import (
	"time"
	"unicode/utf8"
)

const (
	DirRequestFrame  FrameType = 32
	DirResponseFrame FrameType = 33
)

type DirOperation string

const (
	DirList   DirOperation = "list"
	DirMkdir  DirOperation = "mkdir"
	DirRename DirOperation = "rename"
	DirDelete DirOperation = "delete"
)

// DirErrorCode is the only error information returned to the peer. Never send
// a local PathError, which can reveal the actual location of the jail.
type DirErrorCode string

func (e DirErrorCode) Error() string { return string(e) }

const (
	ErrPathOutsideRoot  DirErrorCode = "path_outside_root"
	ErrAlreadyExists    DirErrorCode = "already_exists"
	ErrNotFound         DirErrorCode = "not_found"
	ErrNotEmpty         DirErrorCode = "not_empty"
	ErrInvalidName      DirErrorCode = "invalid_name"
	ErrPermissionDenied DirErrorCode = "permission_denied"
	ErrLimitExceeded    DirErrorCode = "limit_exceeded"
	ErrInvalidRequest   DirErrorCode = "invalid_request"
	ErrDirIO            DirErrorCode = "io_error"
)

// RequestID lives in the v2 header. Paths are profile-relative or, when
// advertised, relative to a drive selected by an X:/ prefix.
// Only list permits the root itself ("" or "."). A rename's Destination is
// the entire proposed relative path. Parents is specific to mkdir.
type DirRequest struct {
	RequestID      uint64         `json:"-"`
	Op             DirOperation   `json:"op"`
	Path           string         `json:"path"`
	Destination    string         `json:"destination,omitempty"`
	ConflictPolicy ConflictPolicy `json:"conflictPolicy,omitempty"`
	Parents        bool           `json:"parents,omitempty"`
	Recursive      bool           `json:"recursive,omitempty"`
	Offset         int            `json:"offset,omitempty"`
	Limit          int            `json:"limit,omitempty"`
}

type DirEntry struct {
	Name     string    `json:"name"`
	IsDir    bool      `json:"isDir"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"modTime"`
	ReadOnly bool      `json:"readOnly"`
}

// Feed NextOffset back as Offset until zero. Listings are sorted by name and
// reflect the filesystem at each request, so restart after a mutation.
// Path is the resolved destination of a rename, including any collision suffix.
type DirResponse struct {
	RequestID  uint64       `json:"-"`
	Error      DirErrorCode `json:"error,omitempty"`
	Entries    []DirEntry   `json:"entries,omitempty"`
	NextOffset int          `json:"nextOffset,omitempty"`
	Path       string       `json:"path,omitempty"`
	Skipped    bool         `json:"skipped,omitempty"`
	Renamed    bool         `json:"renamed,omitempty"`
}

func (q DirRequest) valid() bool {
	switch q.Op {
	case DirList, DirMkdir, DirRename, DirDelete:
	default:
		return false
	}
	return utf8.ValidString(q.Path) && utf8.ValidString(q.Destination) &&
		(q.Op == DirList || (q.Offset == 0 && q.Limit == 0)) &&
		(q.Op == DirMkdir || !q.Parents) && (q.Op == DirDelete || !q.Recursive) &&
		(q.Op == DirRename || (q.Destination == "" && q.ConflictPolicy == ConflictRename)) &&
		q.ConflictPolicy.Validate() == nil
}

func EncodeDirRequest(q DirRequest) ([]byte, error) {
	if !q.valid() {
		return nil, malformed
	}
	return encodeV2(DirRequestFrame, q.RequestID, q)
}

func DecodeDirRequest(b []byte) (DirRequest, error) {
	k, id, err := InspectV2(b)
	var q DirRequest
	if err != nil || k != DirRequestFrame || decodeV2(b, &q) != nil || !q.valid() {
		return DirRequest{}, malformed
	}
	q.RequestID = id
	return q, nil
}

func DecodeDirResponse(b []byte) (DirResponse, error) {
	k, id, err := InspectV2(b)
	var r DirResponse
	if err != nil || k != DirResponseFrame || decodeV2(b, &r) != nil {
		return DirResponse{}, malformed
	}
	switch r.Error {
	case "":
	case ErrPathOutsideRoot, ErrAlreadyExists, ErrNotFound, ErrNotEmpty, ErrInvalidName,
		ErrPermissionDenied, ErrLimitExceeded, ErrInvalidRequest, ErrDirIO:
		if r.Path != "" || r.Skipped || r.Renamed || len(r.Entries) != 0 || r.NextOffset != 0 {
			return DirResponse{}, malformed
		}
	default:
		return DirResponse{}, malformed
	}
	if r.Path != "" {
		if _, err := ParseManagerPath(r.Path, false); err != nil || r.Skipped && r.Renamed ||
			len(r.Entries) != 0 || r.NextOffset != 0 {
			return DirResponse{}, malformed
		}
	} else if r.Skipped || r.Renamed {
		return DirResponse{}, malformed
	}
	// A non-final cursor must account for this page and leave room for at
	// least one more name within the scan budget.
	n := len(r.Entries)
	if n > MaxDirPageSize || r.NextOffset != 0 && (n == 0 || r.NextOffset < n || r.NextOffset >= MaxDirEntries) {
		return DirResponse{}, malformed
	}
	for i, entry := range r.Entries {
		drive := entry.IsDir && driveName(entry.Name)
		if !drive && ValidateFileName(entry.Name) != nil || isReservedName(entry.Name) || entry.Size < 0 ||
			i > 0 && r.Entries[i-1].Name >= entry.Name {
			return DirResponse{}, malformed
		}
	}
	r.RequestID = id
	return r, nil
}

// Handle accepts one authorized v2 directory request. Callers can also use
// DecodeDirRequest to inspect the operation before granting access.
func (s *DirService) Handle(b []byte) ([]byte, error) {
	q, err := DecodeDirRequest(b)
	if err != nil {
		return nil, err
	}
	return EncodeDirResponse(s.Do(q))
}

func EncodeDirResponse(r DirResponse) ([]byte, error) {
	return encodeV2(DirResponseFrame, r.RequestID, r)
}
