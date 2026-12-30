//go:build windows

package winclipboard

import (
	"errors"
	"unsafe"

	"landremote/internal/clipboardwire"
)

var peekMessage = user.NewProc("PeekMessageW")

func (n native) pumpDestroy() {
	var m message
	// PeekMessage dispatches synchronous sent messages before inspecting
	// the queue. Remove only a posted WM_DESTROYCLIPBOARD.
	if ok, _, _ := peekMessage.Call(uintptr(unsafe.Pointer(&m)), n.window, 0x307, 0x307, 1); ok != 0 {
		if m.msg == 0x12 {
			quit.Call(m.wparam)
			n.w.cancelRender()
			return
		}
		dispatch.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (n native) listen(on bool) error {
	proc := removeListener
	if on {
		proc = addListener
	}
	if ok, _, e := proc.Call(n.window); ok == 0 {
		return e
	}
	return nil
}

func (n native) owns() bool {
	hwnd, _, _ := owner.Call()
	return hwnd == n.window
}

func (n native) formatsFor(mask clipboardwire.Format) []uintptr {
	var ids []uintptr
	if mask&clipboardwire.FormatUTF8 != 0 {
		ids = append(ids, cfText)
	}
	if mask&clipboardwire.FormatPNG != 0 {
		ids = append(ids, n.png, cfDIB)
	}
	return ids
}

func (n native) install(m clipboardwire.Message, expected uint32, allowed func() bool, activate func()) (seq uint32, err error) {
	err = n.opened(allowed, func() error {
		if expected == 0 || n.sequence() != expected {
			return ErrNoUpdate
		}
		if ok, _, e := emptyClip.Call(); ok == 0 {
			return e
		}
		// EmptyClipboard may synchronously destroy our previous offer. Publish
		// the new state before CloseClipboard makes it visible to consumers.
		activate()
		for _, id := range n.formatsFor(m.Format) {
			if !allowed() {
				return ErrPaused
			}
			// A successful delayed SetClipboardData also returns NULL.
			setData.Call(id, 0)
			if present, _, _ := available.Call(id); present == 0 {
				return errors.New("clipboard delayed format unavailable")
			}
		}
		seq = n.sequence()
		return nil
	})
	if err == nil {
		after := n.sequence()
		if !n.owns() {
			return 0, ErrNoUpdate
		}
		if after != 0 {
			seq = after
		}
	}
	return
}

// Called with Watcher.mu held after invalidating an unresolved offer.
// A racing local copy always wins, including during an OpenClipboard retry.
func (n native) discard() error {
	if !n.owns() {
		return nil
	}
	return n.opened(func() bool { return true }, func() error {
		if !n.owns() {
			return nil
		}
		if ok, _, err := emptyClip.Call(); ok == 0 {
			return err
		}
		return nil
	})
}

func (n native) renderAll() {
	r := &n.w.render
	r.mu.Lock()
	hasCache := len(r.cache) > 0
	r.mu.Unlock()
	if !hasCache || !n.owns() {
		return
	}
	_ = n.opened(func() bool { return !n.w.paused.Load() && n.w.opts.Allowed() }, func() error {
		if !n.owns() {
			return ErrNoUpdate
		}
		for _, id := range []uintptr{cfText, n.png, cfDIB} {
			n.fulfill(id, true)
		}
		return nil
	})
}

// No OpenClipboard or EmptyClipboard here, including on the failure paths.
func (n native) fulfill(id uintptr, cachedOnly bool) {
	var f clipboardwire.Format
	switch id {
	case cfText:
		f = clipboardwire.FormatUTF8
	case n.png, cfDIB:
		f = clipboardwire.FormatPNG
	default:
		return
	}
	w := n.w
	r := &w.render
	r.mu.Lock()
	epoch := r.epoch
	done := r.published[id]
	r.mu.Unlock()
	if done || !n.owns() {
		return
	}
	ref, v, err := w.resolve(f, cachedOnly)
	if err != nil {
		return
	}
	format := clipFormat{id, v.Data}
	switch id {
	case cfText:
		list, err := formats(Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: string(v.Data)}}, n.png)
		if err != nil {
			return
		}
		format = list[0]
	case cfDIB:
		format.data, err = PNGToDIB(v.Data)
		if err != nil {
			return
		}
	}
	valid := func() bool {
		if !n.owns() || w.paused.Load() || (!cachedOnly && w.closing.Load()) || !w.opts.Allowed() || !w.permitFormat(f) {
			return false
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.epoch == epoch && r.offer.Ref == ref && !r.published[id]
	}
	if !valid() || put(format, valid) != nil {
		return
	}
	seq := n.sequence()
	r.mu.Lock()
	if r.epoch == epoch && r.offer.Ref == ref {
		r.published[id] = true
		w.echo.RecordMaterialized(ref, seq, v.SHA256)
	}
	r.mu.Unlock()
}
