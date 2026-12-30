package clipboardwire

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"sync"
	"time"
)

// Shared with the native endpoint to distinguish policy loss from I/O.
var ErrClipboardDenied = errors.New("clipboard access paused")

// FileErrorCode returns only existing v2 codes. A failed read on one file
// must not revoke an entire tree unless the grant or snapshot was lost.
func FileErrorCode(err error) Code {
	switch {
	case errors.Is(err, ErrClipboardDenied):
		return CodeDenied
	case errors.Is(err, ErrFileStale):
		return CodeStale
	case errors.Is(err, ErrFileBusy):
		return CodeBusy
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	case errors.Is(err, invalid), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, FileCancelError(CodeInvalid)):
		return CodeInvalid
	default:
		// v2 has no generic I/O code. Fail this request only.
		return CodeUnsupported
	}
}

// Stage validates against the same high-water mark without cancelling the
// live lease. The caller must revoke the losing lease after OLE publication.
func (l FileLifetime) Stage(parent context.Context, id Ref, ttl time.Duration) (FileLifetime, context.Context, error) {
	l.revoke = nil
	ctx, err := l.Replace(parent, id, ttl)
	return l, ctx, err
}

// SendFileFrame must honor ctx and wait for transport credit before returning.
// Encode/copy borrowed chunk bytes before returning. Control frames, especially
// Cancel, need independent credit so a stalled bulk send cannot block them.
type SendFileFrame func(ctx context.Context, frame FileFrame) error

// ReadFileRange reads from the local snapshot by index, never by a peer path.
// It must honor cancellation and verify that the file still matches the copy.
type ReadFileRange func(ctx context.Context, req FileContentPullReq, dst []byte) (int, error)

// FileServer serves one copy at a time. Requests reserve credit synchronously
// on the ordered reader, so a subsequent Cancel cannot overtake registration.
// Credit remains charged until the worker exits, even across supersession.
type FileServer struct {
	mu       sync.Mutex
	lifetime FileLifetime
	current  *localFiles
	pending  map[uint64]*fileSend
}

type localFiles struct {
	ctx   context.Context
	offer FileOffer
	read  ReadFileRange
}

type fileSend struct {
	req    FileContentPullReq
	cancel context.CancelCauseFunc
}

// Offer captures only metadata. It does no file I/O, including hashing.
func (s *FileServer) Offer(parent context.Context, o FileOffer, ttl time.Duration, read ReadFileRange) error {
	if read == nil || o.Validate() != nil {
		return invalid
	}
	o.Entries = slices.Clone(o.Entries)
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.lifetime.Replace(parent, o.OfferID, ttl)
	if err != nil {
		return err
	}
	src := &localFiles{ctx, o, read}
	s.current = src
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current == src {
			s.current = nil
		}
	})
	return nil
}

func (s *FileServer) Revoke() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = nil
	s.lifetime.Revoke()
}

// FormatSender binds an ordinary v2 request to a text or PNG alternative
// of the current file copy. The caller retains an immutable local snapshot
// and applies the usual v2 sender credit and cancellation rules.
func (s *FileServer) FormatSender(req Message, data []byte) (*ChunkSender, error) {
	if req.Opcode != OpRequest || req.Validate() != nil {
		return nil, invalid
	}
	s.mu.Lock()
	src := s.current
	s.mu.Unlock()
	if src == nil || src.ctx.Err() != nil || req.Ref != src.offer.OfferID {
		return nil, ErrFileStale
	}
	n := src.offer.TextLen
	if req.Format == FormatPNG {
		n = src.offer.PNGLen
	}
	if src.offer.Format&req.Format == 0 || len(data) != int(n) {
		return nil, invalid
	}
	sender, err := NewChunkSenderContext(src.ctx, req, data)
	if src.ctx.Err() != nil {
		return nil, ErrFileStale
	}
	return sender, err
}

// Cancel ignores late or misrouted frames. The same request ID on a
// different file, range or generation is never sufficient authority.
func (s *FileServer) Cancel(m FileContentPullCancel) bool {
	if m.Validate() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[m.RequestID]
	if p == nil || p.req != m.FileContentPullReq {
		return false
	}
	p.cancel(FileCancelError(m.Code))
	return true
}

// Start returns immediately. On rejection send a matching Cancel with
// CodeBusy, CodeInvalid or CodeStale. The buffered result reports completion
// without requiring a listener on the ordered receive goroutine.
func (s *FileServer) Start(req FileContentPullReq, send SendFileFrame) (<-chan error, error) {
	if send == nil || req.Validate() != nil {
		return nil, invalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.current
	if src == nil || src.ctx.Err() != nil || src.offer.OfferID != req.OfferID {
		return nil, ErrFileStale
	}
	if err := req.ValidateFor(src.offer); err != nil {
		return nil, err
	}
	if len(s.pending) >= MaxFileRequests || s.pending[req.RequestID] != nil {
		return nil, ErrFileBusy
	}
	if s.pending == nil {
		s.pending = make(map[uint64]*fileSend)
	}
	deadline, stop := context.WithTimeout(src.ctx, FileRequestTimeout)
	ctx, cancel := context.WithCancelCause(deadline)
	s.pending[req.RequestID] = &fileSend{req, cancel}
	done := make(chan error, 1)
	go func() {
		err := streamFileRange(ctx, req, src.read, send)
		// A revoked source must wake a receiver that hasn't seen the new
		// copy yet. Never echo a cancellation initiated by that receiver.
		if _, peerCancelled := context.Cause(ctx).(FileCancelError); err != nil && !peerCancelled {
			code := FileErrorCode(err)
			if src.ctx.Err() != nil {
				// An expired or replaced offer is distinct from a request timeout.
				code = CodeStale
			}
			sendFileCancel(src.ctx, send, req, code)
		}
		stop()
		s.mu.Lock()
		delete(s.pending, req.RequestID)
		s.mu.Unlock()
		done <- err
		close(done)
	}()
	return done, nil
}

func streamFileRange(ctx context.Context, req FileContentPullReq, read ReadFileRange, send SendFileFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data := make([]byte, req.Length)
	n, err := read(ctx, req, data)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n != len(data) {
		return io.ErrUnexpectedEOF
	}
	sum := sha256.Sum256(data)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := send(ctx, FileContentPullResp{req, sum}); err != nil {
		return err
	}
	for pos := 0; pos < len(data); pos += MaxChunkPayload {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(pos+MaxChunkPayload, len(data))
		if err := send(ctx, FileContentPullChunk{req, uint32(pos), data[pos:end:end]}); err != nil {
			return err
		}
	}
	// The last chunk has already been accepted by the ordered transport.
	// A replacement in the meantime cannot retract it and must not send
	// a second terminal record for this completed request.
	return nil
}

func sendFileCancel(parent context.Context, send SendFileFrame, req FileContentPullReq, code Code) {
	// The cancellation alone may outlive the request. Send must still gate
	// it against the session grant, like any other control frame.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 100*time.Millisecond)
	defer cancel()
	_ = send(ctx, FileContentPullCancel{req, code})
}
