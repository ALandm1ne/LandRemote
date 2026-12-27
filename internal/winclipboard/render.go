package winclipboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"landremote/internal/clipboardwire"
)

// RenderHandler runs off the message thread. Bind the receiver to request,
// verify Begin.Total against expected, and cancel its assembler on ctx.Done.
// The response transfers ownership of the bytes and the Begin digest.
type RenderHandler func(ctx context.Context, request clipboardwire.Message, expected uint32) (Rendered, error)
type Rendered struct {
	Data   []byte
	SHA256 [32]byte
}

func (v Rendered) validate(f clipboardwire.Format, expected uint32) error {
	if len(v.Data) != int(expected) || sha256.Sum256(v.Data) != v.SHA256 {
		return ErrUnsupported
	}
	return clipboardwire.ValidateData(f, v.Data)
}

type delayedOps interface {
	listen(bool) error
	install(clipboardwire.Message, uint32, func() bool, func()) (uint32, error)
	discard() error
}

// EmptyClipboard can synchronously reenter the owner window on another
// thread. Window callbacks never acquire Watcher.mu, even during teardown.
type renderer struct {
	mu        sync.Mutex
	offer     clipboardwire.Message
	cache     map[clipboardwire.Format]Rendered
	published map[uintptr]bool
	cancel    context.CancelFunc
	next      uint64
}

func (w *Watcher) permit(k clipboardwire.Kind) bool {
	return w.opts.AllowedKind == nil || w.opts.AllowedKind(k)
}
func (w *Watcher) permitFormat(f clipboardwire.Format) bool {
	return (f&clipboardwire.FormatUTF8 == 0 || w.permit(clipboardwire.KindText)) &&
		(f&clipboardwire.FormatPNG == 0 || w.permit(clipboardwire.KindImagePNG))
}

func (w *Watcher) destroyOffer() (unresolved bool) {
	r := &w.render
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	w.echo.ReleaseOffer(r.offer.Ref)
	// One native UTF-16 representation and two image representations.
	want := 0
	if r.offer.Format&clipboardwire.FormatUTF8 != 0 {
		want++
	}
	if r.offer.Format&clipboardwire.FormatPNG != 0 {
		want += 2
	}
	unresolved = len(r.published) < want
	r.offer = clipboardwire.Message{}
	r.cache = nil
	r.published = nil
	return
}

func (w *Watcher) activate(m clipboardwire.Message) {
	w.destroyOffer()
	r := &w.render
	r.mu.Lock()
	r.offer = m
	r.cache = make(map[clipboardwire.Format]Rendered, 2)
	r.published = make(map[uintptr]bool, 3)
	r.mu.Unlock()
}

func (w *Watcher) InstallRemoteOffer(m clipboardwire.Message) error {
	if m.Opcode != clipboardwire.OpOffer || m.Validate() != nil {
		return ErrUnsupported
	}
	expected := w.ops.sequence()
	var cleanup func()
	w.mu.Lock()
	defer func() {
		w.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
	}()
	if !w.gate() || !w.permitFormat(m.Format) {
		return ErrPaused
	}
	ops, ok := w.ops.(delayedOps)
	if !ok || w.opts.Render == nil {
		return ErrUnsupported
	}
	if m.Origin == w.opts.originID() || w.echo.SuppressOffer(m.Ref) {
		return nil
	}
	if expected == 0 || w.ops.sequence() != expected {
		return ErrNoUpdate
	}
	valid := func() bool { return w.allowed() && w.permitFormat(m.Format) }
	var active bool
	seq, err := ops.install(m, expected, valid, func() {
		w.activate(m)
		active = true
	})
	if err == nil && (!active || seq == 0 || w.ops.sequence() != seq) {
		err = ErrNoUpdate
	}
	if err != nil || !valid() {
		if active && w.destroyOffer() {
			_ = ops.discard()
		}
		if err != nil {
			return err
		}
		return ErrPaused
	}
	r := &w.render
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offer.Ref != m.Ref {
		return ErrNoUpdate
	}
	w.echo.RecordOffer(m.Ref, seq)
	w.lastSeq = seq
	w.pending = nil
	w.dropSnapshot()
	if w.opts.CommitRemoteOffer != nil {
		cleanup = w.opts.CommitRemoteOffer(m)
	}
	return nil
}

func renderTimeout(f clipboardwire.Format) time.Duration {
	if f == clipboardwire.FormatUTF8 {
		return 3 * time.Second
	}
	return 10 * time.Second
}

// resolve may wait for the network only on an explicit paste. The separate
// result channel also bounds waits when a transport ignores cancellation.
func (w *Watcher) resolve(f clipboardwire.Format, cachedOnly bool) (clipboardwire.Ref, Rendered, error) {
	var zero clipboardwire.Ref
	if w.paused.Load() || !w.opts.Allowed() || !w.permitFormat(f) {
		return zero, Rendered{}, ErrPaused
	}
	r := &w.render
	r.mu.Lock()
	m := r.offer
	if m.Format&f == 0 {
		r.mu.Unlock()
		return zero, Rendered{}, ErrNoUpdate
	}
	if v, ok := r.cache[f]; ok {
		r.mu.Unlock()
		return m.Ref, v, nil
	}
	if cachedOnly || r.cancel != nil || w.paused.Load() || w.closing.Load() || w.opts.Render == nil {
		r.mu.Unlock()
		return zero, Rendered{}, ErrNoUpdate
	}
	ctx, cancel := context.WithTimeout(context.Background(), renderTimeout(f))
	r.cancel = cancel
	r.next++
	req := clipboardwire.Message{Opcode: clipboardwire.OpRequest, Ref: m.Ref, Format: f, RequestID: r.next}
	r.mu.Unlock()
	defer cancel()
	expected := m.TextLen
	if f == clipboardwire.FormatPNG {
		expected = m.PNGLen
	}
	type result struct {
		v   Rendered
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := w.opts.Render(ctx, req, expected)
		if err == nil {
			err = v.validate(f, expected)
		}
		if err == nil {
			v.Data = bytes.Clone(v.Data)
		}
		ch <- result{v, err}
	}()
	var out result
	// A synchronously sent WM_DESTROYCLIPBOARD must still reach the
	// window procedure while a paste is outstanding.
	pump, canPump := w.ops.(interface{ pumpDestroy() })
	var tick <-chan time.Time
	if canPump {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}
wait:
	for {
		select {
		case <-ctx.Done():
			out.err = ctx.Err()
			break wait
		case out = <-ch:
			break wait
		case <-tick:
			pump.pumpDestroy()
		}
	}
	allowed := !w.paused.Load() && !w.closing.Load() && w.opts.Allowed() && w.permitFormat(f)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offer.Ref != m.Ref || r.next != req.RequestID {
		return zero, Rendered{}, ErrNoUpdate
	}
	r.cancel = nil
	if ctx.Err() != nil {
		return zero, Rendered{}, ctx.Err()
	}
	if !allowed {
		return zero, Rendered{}, ErrPaused
	}
	if out.err != nil {
		return zero, Rendered{}, out.err
	}
	r.cache[f] = out.v
	return m.Ref, out.v, nil
}
