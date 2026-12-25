package winclipboard

import (
	"errors"
	"strings"
	"testing"

	"landremote/internal/clipboardwire"
)

type memoryClip struct {
	seq           uint32
	text          string
	reads, writes int
	before        func()
}

func (m *memoryClip) sequence() uint32 { return m.seq }
func (m *memoryClip) read(allowed func() bool) (Content, uint32, error) {
	if m.before != nil {
		m.before()
	}
	if !allowed() {
		return Content{}, 0, ErrPaused
	}
	m.reads++
	return Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: m.text}}, m.seq, nil
}

func (m *memoryClip) write(c Content, allowed func() bool) (uint32, error) {
	if m.before != nil {
		m.before()
	}
	if !allowed() {
		return 0, ErrPaused
	}
	m.seq++
	m.text = c.Item.Text
	m.writes++
	return m.seq, nil
}

func TestWatcherGate(t *testing.T) {
	active := true
	m := &memoryClip{seq: 1, text: "old"}
	var updates []Content
	w := &Watcher{opts: Options{Origin: "local", Allowed: func() bool { return active }, OnChange: func(c Content) { updates = append(updates, c) }}, ops: m}
	w.ResetBaseline()
	w.notify()
	if m.reads != 0 {
		t.Fatal("exported baseline")
	}
	m.seq++
	m.text = "copy"
	w.notify()
	if len(updates) != 1 || updates[0].Item.UpdateID != 1 || updates[0].Item.Origin != "local" {
		t.Fatal(updates)
	}
	remote := Content{Item: clipboardwire.Item{Origin: "remote", UpdateID: 1, Kind: clipboardwire.KindText, Text: "remote text"}}
	if e := w.Write(remote); e != nil {
		t.Fatal(e)
	}
	w.notify()
	if len(updates) != 1 {
		t.Fatal("remote echo")
	}
	m.seq++
	w.notify()
	if len(updates) != 2 {
		t.Fatal("identical new copy lost")
	}
	w.SetPaused(true)
	m.seq++
	m.text = "lock screen"
	w.notify()
	if _, e := w.Read(); !errors.Is(e, ErrPaused) {
		t.Fatal(e)
	}
	if e := w.Write(remote); !errors.Is(e, ErrPaused) {
		t.Fatal(e)
	}
	w.SetPaused(false)
	w.notify()
	if len(updates) != 2 || m.writes != 1 {
		t.Fatal("exported lock contents")
	}
	active = false
	m.seq++
	w.notify()
	active = true
	m.seq++
	w.notify()
	if len(updates) != 2 {
		t.Fatal("gate transition exported prior copy")
	}
	m.seq++
	w.notify()
	if len(updates) != 3 {
		t.Fatal("fresh copy lost")
	}
	m.seq++
	m.before = func() { active = false }
	w.notify()
	if len(updates) != 3 {
		t.Fatal("race with lock")
	}
	m.before = nil
	active = true
	w.ResetBaseline()
	w.Close()
	if _, e := w.Read(); !errors.Is(e, ErrPaused) {
		t.Fatal(e)
	}
}

func TestWatcherDropsAssemblyAndReplay(t *testing.T) {
	m := &memoryClip{seq: 1}
	w := &Watcher{opts: Options{Origin: "local", Allowed: func() bool { return true }}, ops: m}
	i := clipboardwire.Item{Origin: "remote", UpdateID: 1, Kind: clipboardwire.KindText, Text: strings.Repeat("a", 15000)}
	frames, e := clipboardwire.EncodeItem(i)
	if e != nil {
		t.Fatal(e)
	}
	w.Push(frames[0])
	w.SetPaused(true)
	w.SetPaused(false)
	if _, e = w.Push(frames[1]); e == nil {
		t.Fatal("accepted stale chunk")
	}
	for range 2 {
		for _, b := range frames {
			if _, e := w.Push(b); e != nil {
				t.Fatal(e)
			}
		}
	}
	if m.writes != 1 {
		t.Fatal(m.writes)
	}
	i.Kind = clipboardwire.KindFileList
	i.UpdateID++
	i.Text = ""
	i.Files = []clipboardwire.FileEntry{{Name: "file", Size: 10}}
	frames, e = clipboardwire.EncodeItem(i)
	if e != nil {
		t.Fatal(e)
	}
	meta, e := w.Push(frames[0])
	if e != nil || meta == nil || m.writes != 1 {
		t.Fatal(meta, e)
	}
	w.SetPaused(true)
	w.SetPaused(false)
	if e := w.WriteStaged(*meta, []string{"staged"}); !errors.Is(e, ErrNoUpdate) {
		t.Fatal("stale staging", e)
	}
	meta, e = w.Push(frames[0])
	if e != nil || meta == nil {
		t.Fatal(e)
	}
	m.seq++
	if e := w.WriteStaged(*meta, []string{"staged"}); !errors.Is(e, ErrNoUpdate) {
		t.Fatal("replaced newer local clipboard", e)
	}
}

func TestUnavailableResumeSequence(t *testing.T) {
	m := &memoryClip{seq: 3}
	w := &Watcher{opts: Options{Origin: "local", Allowed: func() bool { return true }}, ops: m}
	w.SetPaused(true)
	m.seq = 0
	w.SetPaused(false)
	m.seq = 7
	if _, e := w.Read(); !errors.Is(e, ErrNoUpdate) || m.reads != 0 {
		t.Fatal("read without a trustworthy baseline", e)
	}
	m.seq++
	if _, e := w.Read(); e != nil {
		t.Fatal(e)
	}
}

func TestWatcherCloseRetriesFailedStop(t *testing.T) {
	attempts := 0
	w := &Watcher{stop: func() error {
		attempts++
		if attempts == 1 {
			return errors.New("transient post failure")
		}
		return nil
	}}
	if w.Close() == nil || w.Close() != nil || w.Close() != nil || attempts != 2 {
		t.Fatal("failed stop was not retried exactly once")
	}
}

type fileMemoryClip struct {
	memoryClip
	content Content
}

func (m *fileMemoryClip) read(allowed func() bool) (Content, uint32, error) {
	if !allowed() {
		return Content{}, 0, ErrPaused
	}
	return m.content, m.seq, nil
}

func (m *fileMemoryClip) readHDROP(_ uintptr, allowed func() bool) (Content, uint32, error) {
	return m.read(allowed)
}

func TestLazyFileSequence(t *testing.T) {
	for _, order := range []string{"worker-first", "notification-first"} {
		for _, change := range []string{"render", "owner", "zero-owner", "unknown-owner", "paths", "reordered", "modified", "text", "zero-sequence", "denied"} {
			t.Run(order+"/"+change, func(t *testing.T) {
				allowed, same := true, true
				m := &fileMemoryClip{content: Content{fileOwner: 7, LocalPaths: []string{"a", "b"}, Item: clipboardwire.Item{Kind: clipboardwire.KindFileList}}}
				if change == "unknown-owner" {
					m.content.fileOwner = 0
				}
				var copies []Content
				revoked := 0
				w := &Watcher{ops: m, opts: Options{
					Origin: "local", LazyFiles: true, Allowed: func() bool { return allowed },
					OnChange:        func(c Content) { copies = append(copies, c) },
					InvalidateFiles: func() { revoked++ },
				}}
				m.seq = 1
				w.ResetBaseline()
				m.seq++
				w.notify()
				if len(copies) != 1 {
					t.Fatal("missing initial copy")
				}
				first := copies[0]
				first.identity.sameSource = func(gate func() bool) bool { return gate() && same }
				revoked = 0
				m.seq++
				wantCopies := 2
				switch change {
				case "render":
					wantCopies = 1
				case "owner":
					m.content.fileOwner++
				case "zero-owner":
					m.content.fileOwner = 0
				case "paths":
					m.content.LocalPaths = []string{"a", "c"}
				case "reordered":
					m.content.LocalPaths = []string{"b", "a"}
				case "modified":
					same = false
				case "text":
					m.content = Content{Item: clipboardwire.Item{Kind: clipboardwire.KindText, Text: "new"}}
				case "zero-sequence":
					m.seq = 0
					wantCopies = 1
				case "denied":
					allowed = false
					wantCopies = 1
				}
				if order == "worker-first" && first.FileCurrent() != (change == "render") {
					t.Fatal("incorrect pre-notification gate")
				}
				w.notify()
				if first.FileCurrent() != (change == "render") || len(copies) != wantCopies {
					t.Fatalf("copies=%d", len(copies))
				}
				if change == "render" {
					if revoked != 0 || w.lastSeq != m.seq {
						t.Fatalf("render revoked %d", revoked)
					}
					return
				}
				allowed, same = true, true
				m.seq = 2
				if first.FileCurrent() || revoked != 1 {
					t.Fatalf("revocations=%d or identity resurrected", revoked)
				}
				if wantCopies == 2 && copies[1].Item.UpdateID <= first.Item.UpdateID {
					t.Fatal("stale update ID")
				}
			})
		}
	}
}
