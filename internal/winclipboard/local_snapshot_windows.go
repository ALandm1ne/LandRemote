package winclipboard

import (
	"context"
	"io"
	"sync"

	"landremote/internal/clipboardwire"
)

type fileSnapshot struct {
	*localFiles
	ctx    context.Context
	cancel context.CancelFunc
}

func (c Content) NewLocalFileSnapshot(parent context.Context, id clipboardwire.Ref, allowed func() bool) (LocalFileSnapshot, error) {
	ctx, cancel := context.WithCancel(parent)
	group, err := c.enumerateFiles(ctx, id, allowed)
	if err != nil {
		cancel()
		return nil, err
	}
	return &fileSnapshot{group, ctx, cancel}, nil
}

func (s *fileSnapshot) Close() error {
	s.cancel()
	return nil
}

func (s *fileSnapshot) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !s.allowed() {
		return ErrPaused
	}
	if s.identity != nil {
		return s.identity.ValidateRead(ctx)
	}
	return nil
}

func (s *fileSnapshot) Revalidate(ctx context.Context) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	err := verifyLocalFiles(s.files, func() bool { return s.check(ctx) == nil })
	if gate := s.check(ctx); gate != nil {
		return gate
	}
	return err
}

func (s *fileSnapshot) ReadRange(parent context.Context, req clipboardwire.FileContentPullReq, dst []byte) (int, error) {
	ctx, cancel := context.WithTimeout(parent, clipboardwire.FileRequestTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if err := s.check(ctx); err != nil {
		return 0, err
	}
	n, err := s.read(ctx, req, dst)
	if err == nil {
		if err = s.check(ctx); err != nil {
			clear(dst[:n])
			return 0, err
		}
	}
	return n, err
}

func (s *fileSnapshot) OpenReader(parent context.Context, index uint32) (io.ReadCloser, error) {
	if err := s.check(parent); err != nil {
		return nil, err
	}
	if index >= uint32(len(s.files)) || s.offer.Entries[index].Attributes&clipboardwire.FileAttributeDirectory != 0 {
		return nil, ErrUnsupported
	}
	ctx, cancel := context.WithCancel(parent)
	return &snapshotReader{snapshot: s, ctx: ctx, cancel: cancel, index: index}, nil
}

type snapshotReader struct {
	snapshot *fileSnapshot
	ctx      context.Context
	cancel   context.CancelFunc
	index    uint32
	mu       sync.Mutex
	pos      int64
}

func (r *snapshotReader) Close() error {
	r.cancel()
	return nil
}

func (r *snapshotReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.snapshot
	if err := s.check(r.ctx); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	size := s.offer.Entries[r.index].Size
	if r.pos == size {
		// Empty files have no range to validate.
		if size == 0 {
			if err := verifyLocalFiles(s.files[r.index:r.index+1], func() bool { return s.check(r.ctx) == nil }); err != nil {
				return 0, err
			}
		}
		return 0, io.EOF
	}
	length := min(int64(len(p)), size-r.pos, clipboardwire.MaxFileRangeBytes)
	req := clipboardwire.FileContentPullReq{
		OfferID: s.offer.OfferID, FileIndex: r.index, Offset: r.pos,
		Length: uint32(length), RequestID: uint64(r.pos) + 1,
	}
	n, err := s.ReadRange(r.ctx, req, p[:length])
	r.pos += int64(n)
	return n, err
}
