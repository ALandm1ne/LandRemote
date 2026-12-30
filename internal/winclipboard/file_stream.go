package winclipboard

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"math"
	"sync"

	"landremote/internal/clipboardwire"
	diag "landremote/internal/interactiondiag"
)

// RemoteFileStream backs a FileContents IStream. Its cursor and one sliding
// read-ahead window are serialized. Close cancels before taking any lock.
type RemoteFileStream struct {
	ctx, paste  context.Context
	cancel      context.CancelCauseFunc
	cleanup     func()
	manager     *DelayedFileOfferManager
	id          clipboardwire.Ref
	index       uint32
	size        int64
	fingerprint [32]byte

	cursor     chan struct{} // single owner of position and cache updates; cancellation bypasses it
	mu         sync.Mutex
	source     FileStreamSource
	pos, start int64
	cache      []byte
}

var (
	_ io.ReaderAt       = (*RemoteFileStream)(nil)
	_ io.ReadSeekCloser = (*RemoteFileStream)(nil)
)

// Open binds FORMATETC.lindex to the immutable descriptor group. Opening,
// seeking, querying the size and reading at EOF never initiate a transfer.
func (m *DelayedFileOfferManager) Open(paste context.Context, id clipboardwire.Ref, index uint32) (*RemoteFileStream, error) {
	if err := paste.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.currentLocked(id)
	if err != nil {
		return nil, err
	}
	if index >= uint32(len(r.offer.Entries)) || r.offer.Entries[index].Attributes&clipboardwire.FileAttributeDirectory != 0 {
		return nil, ErrUnsupported
	}
	select {
	case m.streams <- struct{}{}:
	default:
		return nil, clipboardwire.ErrFileBusy
	}
	ctx, cancel := context.WithCancelCause(r.ctx)
	entry := r.offer.Entries[index]
	s := &RemoteFileStream{
		cursor: make(chan struct{}, 1), ctx: ctx, paste: paste, cancel: cancel, manager: m, source: r.source,
		id: id, index: index, size: entry.Size, fingerprint: entry.Fingerprint,
	}
	diag.Record(diag.Event{Stage: diag.StreamOpen, Operation: id.UpdateID, GrantRev: id.Generation, FileIndex: index})
	stop := context.AfterFunc(paste, func() { cancel(paste.Err()) })
	s.cleanup = sync.OnceFunc(func() {
		stop()
		s.mu.Lock()
		clear(s.cache)
		s.cache = nil
		s.source = nil
		s.mu.Unlock()
		<-m.streams
		diag.Record(diag.Event{Stage: diag.StreamRelease, Operation: id.UpdateID, GrantRev: id.Generation, FileIndex: index})
	})
	context.AfterFunc(ctx, s.cleanup)
	return s, nil
}

func (s *RemoteFileStream) Close() error {
	s.cancel(io.ErrClosedPipe)
	s.cleanup()
	return nil
}

func (s *RemoteFileStream) Size() int64 { return s.size }

// AfterFunc wakes a blocked pull asynchronously. Check the paste context
// directly as well so a synchronous cache hit cannot race past cancellation.
func (s *RemoteFileStream) err() error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	return s.paste.Err()
}

func (s *RemoteFileStream) acquire() error {
	select {
	case s.cursor <- struct{}{}:
		return nil
	case <-s.ctx.Done():
		return s.err()
	}
}
func (s *RemoteFileStream) release() { <-s.cursor }

func (s *RemoteFileStream) Seek(offset int64, whence int) (int64, error) {
	if err := s.acquire(); err != nil {
		return 0, err
	}
	defer s.release()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.err(); err != nil {
		return 0, err
	}
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = s.pos
	case io.SeekEnd:
		base = s.size
	default:
		return s.pos, fs.ErrInvalid
	}
	if offset < -base || offset > math.MaxInt64-base {
		return s.pos, fs.ErrInvalid
	}
	s.pos = base + offset
	return s.pos, nil
}

func (s *RemoteFileStream) Read(p []byte) (int, error) {
	_, n, err := s.readChecked(p, nil)
	return n, err
}

// Check the COM/desktop grant before committing the cursor. No state lock
// is held across an external callback or a request for a new range.
func (s *RemoteFileStream) readChecked(p []byte, valid func() bool) (int64, int, error) {
	if err := s.acquire(); err != nil {
		return 0, 0, err
	}
	defer s.release()
	off := s.pos
	n, err := s.readAt(p, off)
	if valid != nil && !valid() {
		err = ErrPaused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || err == io.EOF {
		if cause := s.err(); cause != nil {
			err = cause
		}
	}
	if err != nil && err != io.EOF {
		clear(p[:n])
		return off, 0, err
	}
	s.pos += int64(n)
	return off, n, err
}

func (s *RemoteFileStream) ReadAt(p []byte, off int64) (int, error) {
	if err := s.acquire(); err != nil {
		return 0, err
	}
	defer s.release()
	n, err := s.readAt(p, off)
	if err == nil || err == io.EOF {
		if cause := s.err(); cause != nil {
			err = cause
		}
	}
	if err != nil && err != io.EOF {
		clear(p[:n])
		return 0, err
	}
	return n, err
}

func (s *RemoteFileStream) readAt(p []byte, off int64) (int, error) {
	if err := s.err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	n := 0
	for n < len(p) {
		if off >= s.size {
			return n, io.EOF
		}
		s.mu.Lock()
		if err := s.err(); err != nil {
			s.mu.Unlock()
			return n, err
		}
		if off < s.start || off-s.start >= int64(len(s.cache)) {
			s.mu.Unlock()
			if err := s.refill(off); err != nil {
				return n, err
			}
			continue
		}
		copied := copy(p[n:], s.cache[off-s.start:])
		s.mu.Unlock()
		n += copied
		off += int64(copied)
	}
	return n, nil
}

func (s *RemoteFileStream) refill(off int64) (err error) {
	s.mu.Lock()
	m, source := s.manager, s.source
	s.mu.Unlock()
	if err := s.err(); err != nil {
		return err
	}

	req := clipboardwire.FileContentPullReq{
		OfferID: s.id, FileIndex: s.index, Offset: off, RequestID: m.next.Add(1),
		Length: uint32(min(s.size-off, clipboardwire.MaxFileRangeBytes)),
	}
	event := diag.Event{Stage: diag.StreamRangeBegin, Operation: s.id.UpdateID, GrantRev: s.id.Generation, RequestID: req.RequestID, FileIndex: s.index, Offset: uint64(off), Expected: req.Length}
	event.ParentSequence = diag.Record(event)
	defer func() {
		event.Stage = diag.StreamRangeComplete
		if err != nil {
			event.Stage = diag.StreamRangeCancel
			event.Cause = uint16(clipboardwire.FileErrorCode(err))
			var code clipboardwire.FileCancelError
			if errors.As(err, &code) {
				event.Cause = uint16(code)
			}
		} else {
			event.Actual = req.Length
		}
		diag.Record(event)
	}()
	ctx, cancel := context.WithTimeout(s.ctx, clipboardwire.FileRequestTimeout)
	defer cancel()
	data, err := waitForPull(ctx, m.pulls, func() ([]byte, error) { return source.Pull(ctx, req) })
	if cause := s.err(); cause != nil {
		return cause
	}
	if errors.Is(err, clipboardwire.ErrFileStale) || errors.Is(err, clipboardwire.FileCancelError(clipboardwire.CodeDenied)) {
		m.RevokeRemote(s.id)
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	if err != nil {
		return err
	}
	if len(data) != int(req.Length) {
		return io.ErrUnexpectedEOF
	}
	// A whole-file fingerprint can be checked when the entire file fits
	// this read. Never request extra bytes for it on a random seek.
	if off == 0 && int64(len(data)) == s.size && s.fingerprint != ([32]byte{}) && sha256.Sum256(data) != s.fingerprint {
		m.RevokeRemote(s.id)
		return clipboardwire.ErrFileStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.err(); err != nil {
		return err
	}
	if cap(s.cache) < len(data) {
		s.cache = make([]byte, len(data))
	}
	s.cache = s.cache[:len(data)]
	copy(s.cache, data)
	s.start = off
	return nil
}
