package clipboardwire

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
)

// FileClient multiplexes a bounded number of exact reads. Push runs on
// the ordered transport reader and never waits for a consumer or a send.
type FileClient struct {
	Send    SendFileFrame
	mu      sync.Mutex
	pending map[uint64]*fileReceive
}

type fileReceive struct {
	req    FileContentPullReq
	done   chan struct{}
	data   []byte
	digest [32]byte
	err    error
}

// Pull implements winclipboard.FileStreamSource. A local timeout, a closed
// stream and a revoked copy all cancel the corresponding remote request.
func (c *FileClient) Pull(parent context.Context, req FileContentPullReq) ([]byte, error) {
	if req.Validate() != nil || c.Send == nil {
		return nil, invalid
	}
	ctx, cancel := context.WithTimeout(parent, FileRequestTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r := &fileReceive{req: req, done: make(chan struct{})}
	c.mu.Lock()
	if len(c.pending) >= MaxFileRequests || c.pending[req.RequestID] != nil {
		c.mu.Unlock()
		return nil, ErrFileBusy
	}
	if c.pending == nil {
		c.pending = make(map[uint64]*fileReceive)
	}
	c.pending[req.RequestID] = r
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, req.RequestID)
		c.mu.Unlock()
	}()
	if err := c.Send(ctx, req); err == nil {
		select {
		case <-ctx.Done():
		case <-r.done:
		}
	} else if ctx.Err() == nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		code := CodeStale
		if errors.Is(err, context.DeadlineExceeded) {
			code = CodeTimeout
		}
		sendFileCancel(ctx, c.Send, req, code)
		return nil, err
	}
	if errors.Is(r.err, invalid) {
		sendFileCancel(ctx, c.Send, req, CodeInvalid)
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.data, nil
}

// Push copies chunk bytes before returning, even when the transport reuses
// the input buffer. Unrelated responses cannot poison another pending read.
func (c *FileClient) Push(m FileFrame) error {
	switch m.(type) {
	case FileContentPullResp, FileContentPullChunk, FileContentPullCancel:
	default:
		return invalid
	}
	req := m.Request()
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.pending[req.RequestID]
	if r == nil || r.req != req {
		return ErrFileStale
	}
	select {
	case <-r.done:
		return ErrFileStale
	default:
	}
	if m.Validate() != nil {
		r.err = invalid
	} else {
		switch v := m.(type) {
		case FileContentPullResp:
			if r.data == nil {
				r.data = make([]byte, 0, req.Length)
				r.digest = v.SHA256
				return nil
			}
			r.err = invalid
		case FileContentPullChunk:
			if r.data == nil || int(v.Position) != len(r.data) {
				r.err = invalid
				break
			}
			r.data = append(r.data, v.Data...)
			if len(r.data) != int(req.Length) {
				return nil
			}
			if sha256.Sum256(r.data) != r.digest {
				r.err = invalid
			}
		case FileContentPullCancel:
			r.err = FileCancelError(v.Code)
		}
	}
	close(r.done)
	return r.err
}

// FileCancelError preserves the peer's bounded reason code.
type FileCancelError Code

func (e FileCancelError) Error() string { return "clipboard file request cancelled by peer" }

func (e FileCancelError) Unwrap() error {
	switch Code(e) {
	case CodeTimeout:
		return context.DeadlineExceeded
	case CodeBusy:
		return ErrFileBusy
	case CodeStale:
		return ErrFileStale
	}
	return context.Canceled
}
