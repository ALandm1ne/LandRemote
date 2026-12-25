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
		ctx: ctx, paste: paste, cancel: cancel, manager: m, source: r.source,
		id: id, index: index, size: entry.Size, fingerprint: entry.Fingerprint,
	}
	stop := context.AfterFunc(paste, func() { cancel(paste.Err()) })
	s.cleanup = sync.OnceFunc(func() {
		stop()
		s.mu.Lock()
		s.cache = nil
		s.source = nil
		s.mu.Unlock()
		<-m.streams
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

func (s *RemoteFileStream) Seek(offset int64, whence int) (int64, error) {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.readAt(p, s.pos)
	if err != nil && err != io.EOF {
		// COM reports zero bytes on failure. A retry must start at the
		// original cursor, including when a later cache refill failed.
		clear(p[:n])
		return 0, err
	}
	s.pos += int64(n)
	return n, err
}

func (s *RemoteFileStream) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readAt(p, off)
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
		if off < s.start || off-s.start >= int64(len(s.cache)) {
			if err := s.refill(off); err != nil {
				return n, err
			}
		}
		if err := s.err(); err != nil {
			return n, err
		}
		copied := copy(p[n:], s.cache[off-s.start:])
		n += copied
		off += int64(copied)
	}
	return n, nil
}

func (s *RemoteFileStream) refill(off int64) error {
	if err := s.err(); err != nil {
		return err
	}
	m, source := s.manager, s.source
	req := clipboardwire.FileContentPullReq{
		OfferID: s.id, FileIndex: s.index, Offset: off, RequestID: m.next.Add(1),
		Length: uint32(min(s.size-off, clipboardwire.MaxFileRangeBytes)),
	}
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
	if cap(s.cache) < len(data) {
		s.cache = make([]byte, len(data))
	}
	s.cache = s.cache[:len(data)]
	copy(s.cache, data)
	s.start = off
	return nil
}
