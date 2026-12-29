package transfer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const checkpointInterval = 1 << 20

// CheckpointRecord is a hint. Never derive a filesystem path, policy or
// accepted offset from the sidecar without checking against the new query.
type CheckpointRecord struct {
	ResumeQuery
	ReceivedBytes int64
	PrefixSHA256  string
	UpdatedAt     time.Time
}

// CheckpointStore owns a destination jail. Share a store across receivers
// using this directory. Only one writer may own a particular partial at once.
type CheckpointStore struct {
	jail   *JailRoot
	drive  string
	active sync.Map

	// An app-selected download has a private destination independent of
	// the basename offered by the sender. Other stores use the wire path.
	downloadName string
	ctx          context.Context
}

func NewCheckpointStore(root string) (*CheckpointStore, error) {
	return NewDriveCheckpointStore(root, "")
}

// NewDownloadCheckpointStore pins the parent of a single app-selected file.
// Cancellation interrupts prefix verification and fences publication.
func NewDownloadCheckpointStore(ctx context.Context, destination string) (*CheckpointStore, error) {
	name := filepath.Base(destination)
	if !filepath.IsAbs(destination) || ValidateFileName(name) != nil || isReservedName(name) {
		return nil, ErrInvalidName
	}
	s, err := NewCheckpointStore(filepath.Dir(destination))
	if err != nil {
		return nil, err
	}
	s.downloadName, s.ctx = name, ctx
	return s, nil
}

// NewDriveCheckpointStore binds one already-authorized root to a wire drive.
// An empty selector accepts only legacy relative names.
func NewDriveCheckpointStore(root, drive string) (*CheckpointStore, error) {
	if drive != "" && !driveName(drive) {
		return nil, ErrPathOutsideRoot
	}
	j, err := NewJailRoot(root)
	if err != nil {
		return nil, err
	}
	return &CheckpointStore{jail: j, drive: drive}, nil
}

// Close after disconnecting the receivers that use this store.
func (s *CheckpointStore) Close() error { return s.jail.Close() }

// CheckpointPreview is a single local selection. Its verifier retains the
// original evidence independently of the fields shown to the user.
type CheckpointPreview struct {
	Record  CheckpointRecord
	Err     error
	discard func(*partial) error
}

// Discard cancels a paused transfer locally. The owner supplies the original
// transfer ID, file ID and path. Active receivers must use Cancel instead.
// A fresh manager must supply a verified preview for explicit disposal.
func (s *CheckpointStore) Discard(q ResumeQuery, selected ...CheckpointPreview) error {
	if err := q.normalize(); err != nil {
		return err
	}
	p, err := s.begin(q)
	if err != nil {
		return err
	}
	return errors.Join(p.discard(selected...), p.close())
}

type partial struct {
	store         *CheckpointStore
	dir           *JailRoot
	q             ResumeQuery
	name          string
	rel           string
	file          *os.File
	digest        hash.Hash
	offset, saved int64
}

func checkpointName(q ResumeQuery) string {
	key := sha256.Sum256([]byte(q.RelativePath))
	return fmt.Sprintf(".landremote-%016x-%08x-%x.lrpart", q.TransferID, q.FileID, key[:16])
}

func (s *CheckpointStore) begin(q ResumeQuery) (*partial, error) {
	target, err := ParseManagerPath(q.RelativePath, false)
	if err != nil {
		return nil, err
	}
	if target.Drive != s.drive {
		return nil, ErrPathOutsideRoot
	}
	if s.downloadName != "" {
		if ValidateFileName(target.Rel) != nil {
			return nil, ErrInvalidName
		}
		target.Rel = s.downloadName
	}
	path, err := s.jail.resolve(target.Rel, false)
	if err != nil {
		return nil, err
	}
	// Pin the parent. A concurrent move cannot redirect later operations
	// into a different directory or move the publication across volumes.
	fs, err := s.jail.fs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	name := checkpointName(q)
	if s.downloadName != "" {
		name = strings.TrimSuffix(name, ".lrpart") + ".part"
	}
	if _, busy := s.active.LoadOrStore(name, true); busy {
		fs.Close()
		return nil, errors.New("checkpoint in use")
	}
	p := &partial{store: s, dir: &JailRoot{fs}, q: q, rel: path, name: name, digest: sha256.New()}
	return p, nil
}

func (p *partial) closeFile() error {
	if p.file == nil {
		return nil
	}
	err := p.file.Close()
	p.file = nil
	return err
}

func (p *partial) close() error {
	defer p.store.active.Delete(p.name)
	return errors.Join(p.closeFile(), p.dir.Close())
}

// Inspect both artifacts before reading or deleting either one. A stale file
// is unlinked and recreated exclusively, never truncated through a hard link.
func (p *partial) artifact(name string) (os.FileInfo, error) {
	info, err := p.dir.fs.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if unsafeLink(info) || !info.Mode().IsRegular() {
		return nil, ErrPathOutsideRoot
	}
	return info, nil
}

func (p *partial) remove(name string) error {
	info, err := p.artifact(name)
	if err != nil || info == nil {
		return err
	}
	return p.dir.fs.Remove(name)
}

func (p *partial) discard(selected ...CheckpointPreview) error {
	if len(selected) != 0 {
		if len(selected) != 1 || selected[0].discard == nil || selected[0].Err != nil {
			return ErrInvalidRequest
		}
		// This branch keeps both verified handles pinned until disposition.
		return selected[0].discard(p)
	}
	return errors.Join(p.closeFile(), p.remove(p.name+".json"), p.remove(p.name))
}

func (p *partial) reset() error {
	if err := p.discard(); err != nil {
		return err
	}
	p.digest.Reset()
	p.offset, p.saved = 0, 0
	f, err := p.openFile(true)
	if err != nil {
		return err
	}
	p.file = f
	return p.checkpoint()
}

func (p *partial) restore() error {
	part, err := p.artifact(p.name)
	if err != nil {
		return err
	}
	meta, err := p.artifact(p.name + ".json")
	if err != nil {
		return err
	}
	if part == nil || meta == nil || part.Size() > p.q.TotalSize || meta.Size() > MaxWireMessageBytes {
		return p.reset()
	}
	f, err := p.dir.fs.Open(p.name + ".json")
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxWireMessageBytes+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	var cp CheckpointRecord
	if len(b) > MaxWireMessageBytes || decodeObject(b, &cp) != nil ||
		cp.ResumeQuery != p.q || cp.UpdatedAt.IsZero() || cp.ReceivedBytes != part.Size() || !validDigest(cp.PrefixSHA256) {
		return p.reset()
	}
	p.file, err = p.openFile(false)
	if err != nil {
		return err
	}
	info, err := p.file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, part) || !singleLink(p.file, info) || info.Size() != cp.ReceivedBytes {
		return p.reset()
	}
	if _, err := io.CopyN(p.digest, p.reader(p.file), cp.ReceivedBytes); err != nil {
		if errors.Is(err, io.EOF) {
			return p.reset()
		}
		return err
	}
	if p.sum() != cp.PrefixSHA256 {
		return p.reset()
	}
	p.offset, p.saved = cp.ReceivedBytes, cp.ReceivedBytes
	return nil
}

type checkpointReader struct {
	ctx context.Context
	r   io.Reader
}

func (r checkpointReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func (p *partial) reader(r io.Reader) io.Reader {
	if p.store.ctx != nil {
		return checkpointReader{p.store.ctx, r}
	}
	return r
}

func (p *partial) sum() string { return hex.EncodeToString(p.digest.Sum(nil)) }

// Flush data before publishing its metadata. A crash between these steps
// leaves a length mismatch which the next restore will reject.
func (p *partial) checkpoint() error {
	if err := p.file.Sync(); err != nil {
		return err
	}
	rec := CheckpointRecord{p.q, p.offset, p.sum(), time.Now().UTC()}
	tmp := ".landremote-" + rand.Text() + ".tmp"
	f, err := p.dir.fs.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(rec); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = p.dir.fs.Rename(tmp, p.name+".json")
	}
	if err != nil {
		return errors.Join(err, p.remove(tmp))
	}
	p.saved = p.offset
	return nil
}

func (p *partial) write(c ResumeChunk) error {
	if c.FileID != p.q.FileID || c.Offset != p.offset || int64(len(c.Data)) > p.q.TotalSize-p.offset {
		return malformed
	}
	n, err := p.file.Write(c.Data)
	p.digest.Write(c.Data[:n])
	p.offset += int64(n)
	if err != nil {
		return err
	}
	if n != len(c.Data) {
		return io.ErrShortWrite
	}
	if p.offset-p.saved >= checkpointInterval {
		return p.checkpoint()
	}
	return nil
}

// Re-read the actual file, including the restored prefix, before publication.
// A streaming digest alone would miss same-length edits to bytes already read.
func (p *partial) verify(sum string) error {
	if p.offset != p.q.TotalSize || p.sum() != sum || p.q.FinalSHA256 != "" && p.q.FinalSHA256 != sum {
		return errors.New("file size or SHA-256 mismatch")
	}
	h := sha256.New()
	if _, err := io.Copy(h, p.reader(io.NewSectionReader(p.file, 0, p.offset))); err != nil {
		return err
	}
	actual, err := p.file.Stat()
	if err != nil {
		return err
	}
	named, err := p.artifact(p.name)
	if err != nil {
		return err
	}
	if actual.Size() != p.offset || hex.EncodeToString(h.Sum(nil)) != sum ||
		named == nil || !os.SameFile(actual, named) || !singleLink(p.file, actual) {
		return errors.New("partial changed before publication")
	}
	return nil
}

func (p *partial) commit(sum string, start int64) (ResumeResult, error) {
	rel := p.rel
	name, skip, renamed, err := ResolveDestinationPath(".", filepath.Base(rel), p.q.ConflictPolicy, p.dir.exists)
	if err != nil {
		return ResumeResult{}, err
	}
	target := ManagerPath{Drive: p.store.drive, Rel: filepath.ToSlash(filepath.Join(filepath.Dir(rel), name))}
	result := ResumeResult{p.q.FileID, start, target.String(), skip, renamed}
	if _, err := ParseManagerPath(result.RelativePath, false); err != nil {
		return ResumeResult{}, err
	}
	if _, err := encodeV2(ResumeResultFrame, p.q.TransferID, result); err != nil {
		return ResumeResult{}, err
	}
	if skip {
		if err := p.discard(); err != nil {
			return ResumeResult{}, err
		}
		return result, nil
	}
	overwrite := p.q.ConflictPolicy == ConflictOverwrite
	if overwrite {
		// Never overwrite a device, socket, directory or link.
		if _, err := p.artifact(name); err != nil {
			return ResumeResult{}, err
		}
	}
	if err := p.checkpoint(); err != nil {
		return ResumeResult{}, err
	}
	if err := p.verify(sum); err != nil {
		if p.store.ctx != nil && p.store.ctx.Err() != nil {
			return ResumeResult{}, err
		}
		return ResumeResult{}, errors.Join(err, p.discard())
	}
	parent, err := p.store.jail.fs.Stat(filepath.Dir(rel))
	if err != nil {
		return ResumeResult{}, err
	}
	pinned, err := p.dir.fs.Stat(".")
	if err != nil || !os.SameFile(parent, pinned) {
		return ResumeResult{}, ErrPathOutsideRoot
	}
	if p.store.ctx != nil && p.store.ctx.Err() != nil {
		return ResumeResult{}, p.store.ctx.Err()
	}
	if err := p.publish(name, overwrite); err != nil {
		return ResumeResult{}, err
	}
	// A nonempty result means publication succeeded, even if cleanup failed.
	return result, errors.Join(p.closeFile(), p.remove(p.name+".json"))
}
