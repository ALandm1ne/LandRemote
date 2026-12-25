package winclipboard

import (
	"bytes"
	"context"
	"crypto/sha256"

	"landremote/internal/clipboardwire"
)

// OfferCallback runs synchronously like OnChange. Queue only the metadata.
type OfferCallback func(clipboardwire.Message)

// snapshot is immutable. Only the current copy can start a new stream.
type snapshot struct {
	ctx       context.Context
	revoke    context.CancelFunc
	offer     clipboardwire.Message
	seq       uint32
	text, png []byte
}

func (w *Watcher) dropSnapshot() {
	if w.snapshot != nil {
		w.snapshot.revoke()
		w.snapshot = nil
	}
}

func (o Options) originID() [16]byte {
	if o.OriginID != ([16]byte{}) {
		return o.OriginID
	}
	sum := sha256.Sum256([]byte(o.Origin))
	return [16]byte(sum[:16])
}

func (w *Watcher) freeze(c Content, seq uint32) (*snapshot, error) {
	s := &snapshot{seq: seq}
	s.offer = clipboardwire.Message{Opcode: clipboardwire.OpOffer, Ref: clipboardwire.Ref{Origin: w.opts.originID(), UpdateID: c.Item.UpdateID, Generation: w.opts.Generation}}
	if c.Item.Kind == clipboardwire.KindText || c.hasText {
		if !w.permit(clipboardwire.KindText) {
			return nil, ErrPaused
		}
		if len(c.Item.Text) > clipboardwire.MaxTextBytes {
			return nil, ErrUnsupported
		}
		s.text = []byte(c.Item.Text)
		if err := clipboardwire.ValidateData(clipboardwire.FormatUTF8, s.text); err != nil {
			return nil, err
		}
		s.offer.Format |= clipboardwire.FormatUTF8
		s.offer.TextLen = uint32(len(s.text))
	}
	if c.Item.Kind == clipboardwire.KindImagePNG {
		if !w.permit(clipboardwire.KindImagePNG) {
			return nil, ErrPaused
		}
		if len(c.Item.ImagePNG) > clipboardwire.MaxPNGBytesV2 {
			return nil, ErrUnsupported
		}
		s.png = bytes.Clone(c.Item.ImagePNG)
		if err := clipboardwire.ValidatePNG(s.png); err != nil {
			return nil, err
		}
		s.offer.Format |= clipboardwire.FormatPNG
		s.offer.PNGLen = uint32(len(s.png))
	}
	if err := s.offer.Validate(); err != nil {
		return nil, err
	}
	s.ctx, s.revoke = context.WithCancel(context.Background())
	return s, nil
}

// SnapshotSender serves only a matching live offer. Stop sending when the
// session is suspended or the peer cancels the request.
func (w *Watcher) SnapshotSender(request clipboardwire.Message) (*clipboardwire.ChunkSender, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.gate() || !w.permitFormat(request.Format) {
		return nil, ErrPaused
	}
	s := w.snapshot
	if s == nil || s.seq != w.ops.sequence() || s.offer.Ref != request.Ref || s.offer.Format&request.Format == 0 {
		return nil, ErrNoUpdate
	}
	data := s.text
	if request.Format == clipboardwire.FormatPNG {
		data = s.png
	}
	sender, err := clipboardwire.NewChunkSenderContext(s.ctx, request, data)
	if err != nil {
		return nil, err
	}
	if !w.gate() || !w.permitFormat(request.Format) || s.seq != w.ops.sequence() {
		w.dropSnapshot()
		return nil, ErrNoUpdate
	}
	return sender, nil
}
