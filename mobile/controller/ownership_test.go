package controller

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/viewerwire"
)

func testAU(cfg viewerwire.VideoConfig) media.AccessUnit {
	return media.AccessUnit{
		ID:   media.AUIdentity{Epoch: cfg.Epoch, ConfigID: cfg.ConfigID, Seq: 9007199254741001},
		Data: []byte{0, 0, 0, 1, 0x65, 0x88, 0x84}, Keyframe: true, Tagged: true, RawRTP90k: 1234, ReceivedNS: 77, CaptureNS: 66,
		Tag: media.FrameTag{Epoch: 1, Serial: 2, Proof: [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
	}
}

func TestCopyBeforeReturn(t *testing.T) {
	var copied []byte
	c, s, cfg := testSink(t, &callbacks{au: func(b []byte) int32 {
		// Native must own the packet before returning acceptance. Poison
		// the borrowed buffer immediately to expose any retained alias.
		copied = bytes.Clone(b)
		clear(b)
		return 0
	}})
	au := testAU(cfg)
	before := bytes.Clone(au.Data)
	if err := s.Submit(au); err == nil || copied != nil {
		t.Fatal("delivered before config ACK")
	}
	acknowledge(t, c, s)
	if err := s.Submit(au); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(au.Data, before) || bytes.Contains(copied, au.Tag.Proof[:]) {
		t.Fatal("borrowed AU storage or leaked proof")
	}
	clear(au.Data)
	got, err := viewerwire.DecodeAU2(copied)
	if err != nil || got.ID != au.ID || !bytes.Equal(got.Data, before) || !got.Tagged || !got.Keyframe || got.RawRTP90k != au.RawRTP90k || got.Tag != (media.FrameTag{}) {
		t.Fatalf("invalid native copy: %+v %v", got, err)
	}
}

func TestSinkReturnCodes(t *testing.T) {
	for _, stop := range []int32{2, -1, 99} {
		var calls int
		c, s, cfg := testSink(t, &callbacks{au: func([]byte) int32 {
			calls++
			switch calls {
			case 1:
				return 1
			case 2:
				return 0
			default:
				return stop
			}
		}})
		acknowledge(t, c, s)
		au := testAU(cfg)
		for _, want := range []error{clientcore.ErrOverloaded, nil, clientcore.ErrClosed, clientcore.ErrClosed} {
			if err := s.Submit(au); !errors.Is(err, want) {
				t.Fatalf("return %d: got %v want %v", stop, err, want)
			}
			au.ID.Seq++
		}
		if calls != 3 || c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)) == nil {
			t.Fatal("terminal result did not fence sink")
		}
	}
}

func awaitSignal(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("callback or close deadlocked")
	}
}

func assertDrained(t *testing.T, c *Client) {
	t.Helper()
	awaitSignal(t, c.done)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closing || c.callbacks != 0 || c.events != nil || c.sink != nil {
		t.Fatal("callback ownership retained after shutdown")
	}
}

func TestConcurrentCloseOwnership(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	e := &callbacks{au: func([]byte) int32 {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return 0
	}}
	c, s, cfg := testSink(t, e)
	acknowledge(t, c, s)
	au := testAU(cfg)
	submitted := make(chan struct{})
	go func() {
		defer close(submitted)
		if err := s.Submit(au); err != nil {
			t.Error(err)
		}
	}()
	awaitSignal(t, entered)
	// Every closer must be able to run while native code still owns a ticket.
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	closedAll := make(chan struct{})
	go func() { wg.Wait(); close(closedAll) }()
	awaitSignal(t, closedAll)
	c.mu.Lock()
	owned := c.closing && c.events == e && c.callbacks == 1
	c.mu.Unlock()
	if !owned {
		t.Fatal("dropped callback owner before drain")
	}
	select {
	case <-c.done:
		t.Fatal("drain finished while callback active")
	default:
	}
	if err := s.Submit(au); !errors.Is(err, clientcore.ErrClosed) || calls.Load() != 1 {
		t.Fatal("callback entered after close fence")
	}
	if c.SetForeground(true) == nil || c.Request(connectRequest) != closed || c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)) == nil {
		t.Fatal("accepted work after close fence")
	}
	unblock()
	awaitSignal(t, submitted)
	assertDrained(t, c)
}

func TestReentrantClose(t *testing.T) {
	e := &callbacks{}
	c := testClient(t, e)
	e.state = func(string) {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := c.SetForeground(true); err != nil {
			t.Error(err)
		}
	}()
	awaitSignal(t, returned)
	assertDrained(t, c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredSinkCannotCloseSuccessor(t *testing.T) {
	c, old, cfg := testSink(t, &callbacks{})
	acknowledge(t, c, old)
	current := newSink(c, c.hardware)
	c.sink = current
	if err := old.Submit(testAU(cfg)); !errors.Is(err, clientcore.ErrClosed) {
		t.Fatal("retired callback escaped", err)
	}
	if err := old.Close(); err != nil || c.sink != current {
		t.Fatal("retired sink displaced current owner")
	}
}
