package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var checkpointPattern = regexp.MustCompile("^[.]landremote-[0-9a-f]{16}-[0-9a-f]{8}-[0-9a-f]{32}[.]lrpart$")

type checkpointResolver func(ResumeQuery) (*CheckpointStore, error)

// Checkpoints inspects this directory only. resolve must reauthorize the
// query and open a fresh store for its original receive root. Neither
// listing nor verification enters the receiver's restore/reset path.
func (s *CheckpointStore) Checkpoints(ctx context.Context, resolve checkpointResolver) ([]CheckpointPreview, error) {
	if resolve == nil {
		return nil, ErrPermissionDenied
	}
	dir, err := s.jail.fs.Stat(".")
	if err != nil {
		return nil, err
	}
	names, err := (&DirService{jail: s.jail}).names(".", MaxDirEntries)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var previews []CheckpointPreview
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !isReservedName(name) {
			continue
		}
		if !checkpointPattern.MatchString(name) {
			if i > 0 && name == names[i-1]+".json" && checkpointPattern.MatchString(names[i-1]) {
				continue
			}
			previews = append(previews, CheckpointPreview{Err: errors.New("unrecognized or orphaned checkpoint file")})
			continue
		}
		var preview CheckpointPreview
		preview.Err = inspectCheckpoint(ctx, s.jail, name, func(e checkpointEvidence, _, _ *os.File) error {
			e.dir = dir
			var err error
			e.root, err = e.authorizedRoot(resolve)
			if err != nil {
				return err
			}
			preview.Record = e.record
			preview.discard = func(p *partial) error {
				return e.discard(ctx, p, resolve)
			}
			return nil
		})
		previews = append(previews, preview)
	}
	return previews, nil
}

type checkpointEvidence struct {
	record     CheckpointRecord
	root, dir  os.FileInfo
	part, meta os.FileInfo
}

func (e checkpointEvidence) discard(ctx context.Context, p *partial, resolve checkpointResolver) error {
	if p.q != e.record.ResumeQuery || !sameRoot(p.dir, e.dir) || !sameRoot(p.store.jail, e.root) {
		return ErrPathOutsideRoot
	}
	return inspectCheckpoint(ctx, p.dir, p.name, func(now checkpointEvidence, part, meta *os.File) error {
		if !e.matches(now) {
			return errors.New("checkpoint changed since selection")
		}
		// Recheck authority after hashing, immediately before disposal.
		current, err := e.authorizedRoot(resolve)
		if err != nil || !os.SameFile(current, e.root) || ctx.Err() != nil ||
			!singleLink(part, now.part) || !singleLink(meta, now.meta) {
			return ErrPermissionDenied
		}
		if err := deletePinned(part); err != nil {
			return fmt.Errorf("partial and sidecar retained: %w", err)
		}
		if err := deletePinned(meta); err != nil {
			return fmt.Errorf("partial marked for deletion, sidecar remains: %w", err)
		}
		return nil
	})
}

func (e checkpointEvidence) matches(other checkpointEvidence) bool {
	return e.record == other.record && os.SameFile(e.part, other.part) && os.SameFile(e.meta, other.meta) &&
		e.part.ModTime().Equal(other.part.ModTime()) && e.meta.ModTime().Equal(other.meta.ModTime())
}

func sameRoot(j *JailRoot, expected os.FileInfo) bool {
	actual, err := j.fs.Stat(".")
	return err == nil && os.SameFile(actual, expected)
}

func (e checkpointEvidence) authorizedRoot(resolve checkpointResolver) (os.FileInfo, error) {
	store, err := resolve(e.record.ResumeQuery)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, ErrPermissionDenied
	}
	defer store.Close()
	p, err := store.begin(e.record.ResumeQuery)
	if err != nil {
		return nil, err
	}
	defer p.close()
	if !sameRoot(p.dir, e.dir) {
		return nil, ErrPathOutsideRoot
	}
	return store.jail.fs.Stat(".")
}

// Keep both handles open and deny shared write and delete for the whole
// inspection, including any disposition. Never remove an artifact by name.
func inspectCheckpoint(ctx context.Context, dir *JailRoot, name string, use func(checkpointEvidence, *os.File, *os.File) error) (err error) {
	part, err := dir.openMovable(name, movableCheckpoint, false)
	if err != nil {
		return fmt.Errorf("partial busy or unavailable: %w", err)
	}
	defer func() { err = errors.Join(err, part.Close()) }()
	meta, err := dir.openMovable(name+".json", movableCheckpoint, false)
	if err != nil {
		return fmt.Errorf("sidecar busy or unavailable: %w", err)
	}
	defer func() { err = errors.Join(err, meta.Close()) }()
	var e checkpointEvidence
	if e.part, err = checkpointFile(part); err != nil {
		return err
	}
	if e.meta, err = checkpointFile(meta); err != nil {
		return err
	}
	if e.meta.Size() > MaxWireMessageBytes {
		return ErrLimitExceeded
	}
	b, err := io.ReadAll(io.LimitReader(meta, MaxWireMessageBytes+1))
	if err != nil || int64(len(b)) != e.meta.Size() || decodeObject(b, &e.record) != nil {
		return errors.New("invalid checkpoint sidecar")
	}
	// Only accept the exact schema our checkpoint writer produces, including
	// zero-valued fields. Decoding alone permits missing or duplicate keys.
	cp := e.record
	canonical, err := json.Marshal(cp)
	q := cp.ResumeQuery
	if err != nil || !bytes.Equal(bytes.TrimSpace(b), canonical) || q.normalize() != nil || q != cp.ResumeQuery ||
		q.FileID != 1 || !validDigest(q.FinalSHA256) || checkpointName(q) != name ||
		cp.UpdatedAt.IsZero() || cp.UpdatedAt.After(time.Now()) || cp.UpdatedAt.Location() != time.UTC ||
		cp.ReceivedBytes < 0 || cp.ReceivedBytes > q.TotalSize || cp.ReceivedBytes != e.part.Size() ||
		!validDigest(cp.PrefixSHA256) || cp.ReceivedBytes == q.TotalSize && cp.PrefixSHA256 != q.FinalSHA256 {
		return errors.New("unverified checkpoint metadata")
	}
	h := sha256.New()
	if err := readPrefix(ctx, part, h, cp.ReceivedBytes); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != cp.PrefixSHA256 {
		return errors.New("checkpoint prefix mismatch")
	}
	return use(e, part, meta)
}

func checkpointFile(f *os.File) (os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || unsafeLink(info) || !singleLink(f, info) {
		return nil, ErrPathOutsideRoot
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, ErrPermissionDenied
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, ErrPermissionDenied
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return nil, ErrPermissionDenied
	}
	if !owner.Equals(user.User.Sid) {
		defaultOwner, ownerErr := currentTokenOwner(token)
		if ownerErr != nil || !owner.Equals(defaultOwner) {
			return nil, ErrPermissionDenied
		}
	}
	return info, nil
}

func currentTokenOwner(token windows.Token) (*windows.SID, error) {
	var n uint32
	err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &n)
	if err != windows.ERROR_INSUFFICIENT_BUFFER || n < uint32(unsafe.Sizeof((*windows.SID)(nil))) {
		return nil, err
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], n, &n); err != nil {
		return nil, err
	}
	type tokenOwner struct{ Owner *windows.SID }
	owner := (*tokenOwner)(unsafe.Pointer(&buf[0])).Owner
	if owner == nil {
		return nil, ErrPermissionDenied
	}
	return owner.Copy()
}
