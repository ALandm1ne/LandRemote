package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateFileName(t *testing.T) {
	for _, n := range []string{"a", "中文 📷.png", "cön", "COM10.txt", "a.b.c", ".hidden", strings.Repeat("b", 240)} {
		if e := ValidateFileName(n); e != nil {
			t.Fatal(n, e)
		}
	}
	for _, n := range []string{"", ".", "..", "../x", `a\b`, "C:", `D:\docs`, "x:ads", "x?", "a*b", "a\"b", "a<b", ">", "a|b", "a\x00b", "\x1f", ".x ", "x.", "Con", "con.foo", "prN.", "AUX.x", "nUL.foo.bar", "LPT1", "lPt9.zip", "COM1", "com9.doc", "COM¹.txt", "CON .txt", string([]byte{255}), strings.Repeat("a", 241), strings.Repeat("界", 81)} {
		if ValidateFileName(n) == nil {
			t.Errorf("accepted %q", n)
		}
	}
}

func FuzzValidateFileName(f *testing.F) {
	for _, s := range []string{"file", `..\x`, "con.txt", "résumé"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, n string) {
		if ValidateFileName(n) == nil && (len(n) == 0 || len(n) > 240 || strings.ContainsAny(n, "/:\\")) {
			t.Fatalf("unsafe %q", n)
		}
	})
}

func TestUniqueName(t *testing.T) {
	for base, want := range map[string]string{"foo.txt": "foo (2).txt", "bundle.tar.gz": "bundle.tar (2).gz", "README": "README (2)", ".profile": ".profile (2)"} {
		n := 0
		got, e := UniqueFileName(base, func(string) bool {
			n++
			return n <= 2
		})
		if e != nil || got != want {
			t.Fatal(got, e)
		}
	}
	base := strings.Repeat("é", 120)
	got, e := UniqueFileName(base, func(n string) bool { return n == base })
	if e != nil || ValidateFileName(got) != nil {
		t.Fatal(got, e)
	}
}

type testLink struct {
	send   func([]byte) error
	amount atomic.Uint64
	low    func()
}

func (l *testLink) Send(b []byte) error {
	if len(b) > MaxWireMessageBytes {
		return errors.New("oversized frame")
	}
	return l.send(b)
}

func (l *testLink) BufferedAmount() uint64 { return l.amount.Load() }
func (l *testLink) OnBufferedAmountLow(low uint64, f func()) {
	if low != DefaultLowWaterBytes {
		panic("bad threshold")
	}
	l.low = f
}

type disk struct{ dir string }

func (d disk) Resolve(Offer) (string, error) { return d.dir, nil }
func (d disk) Create(dir string, f OfferFile) (*Incoming, error) {
	p, e := os.CreateTemp(dir, "partial-*")
	if e != nil {
		return nil, e
	}
	return NewIncoming(&diskTemp{p, dir, f.Name}, f.Size), nil
}

type diskTemp struct {
	*os.File
	dir, base string
}

func (d *diskTemp) Publish() (string, error) {
	if e := d.Close(); e != nil {
		return "", e
	}
	name, e := UniqueFileName(d.base, func(n string) bool {
		_, e := os.Stat(filepath.Join(d.dir, n))
		return e == nil
	})
	if e == nil {
		e = os.Link(d.Name(), filepath.Join(d.dir, name))
	}
	if e == nil {
		e = os.Remove(d.Name())
	}
	return name, e
}

func (d *diskTemp) Abort() error {
	d.Close()
	return os.Remove(d.Name())
}

type pipe struct {
	s   *Sender
	r   *Receiver
	out *testLink
	dir string
}

func newPipe(t *testing.T, approve func(Offer) error) *pipe {
	t.Helper()
	p := &pipe{out: &testLink{}, dir: t.TempDir()}
	back := &testLink{}
	p.s = NewSender(p.out)
	p.r = NewReceiver(back, disk{p.dir}, approve)
	back.send = p.s.Handle
	p.out.send = p.r.Handle
	return p
}

func allow(Offer) error { return nil }

func TestCancelInterruptsBlockedRead(t *testing.T) {
	ctx := timeout(t)
	p := newPipe(t, allow)
	o, _ := fixture()
	reader, writer := io.Pipe()
	defer writer.Close()
	opened := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- p.s.Send(ctx, o, func(context.Context, OfferFile) (io.ReadCloser, error) {
			close(opened)
			return reader, nil
		})
	}()
	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	p.s.Cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cancel failed to interrupt source read")
	}
}
func fixture() (Offer, [][]byte) {
	p := bytes.Repeat([]byte("data"), 20*1024)
	return Offer{TransferID: 5, TargetKind: Drop, DropX: -20, DropY: 85, HasDropPoint: true, Files: []OfferFile{{1, "report.txt", int64(len(p))}, {2, "empty", 0}}}, [][]byte{p, nil}
}

func run(ctx context.Context, p *pipe, o Offer, files [][]byte) error {
	return p.s.Send(ctx, o, func(_ context.Context, f OfferFile) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(files[int(f.FileID)-1])), nil
	})
}

func timeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestEndToEnd(t *testing.T) {
	ctx := timeout(t)
	o, files := fixture()
	p := newPipe(t, func(got Offer) error {
		if !got.HasDropPoint || got.DropX != -20 || got.DropY != 85 {
			t.Error("lost destination")
		}
		return nil
	})
	if e := os.WriteFile(filepath.Join(p.dir, "report.txt"), []byte("old"), 0600); e != nil {
		t.Fatal(e)
	}
	paused := make(chan struct{})
	var once sync.Once
	p.out.send = func(b []byte) error {
		k, _, _ := Inspect(b)
		if k == Done {
			var v FileDone
			if e := decodeControl(b, o.TransferID, &v, &v.TransferID); e != nil {
				return e
			}
			sum := sha256.Sum256(files[v.FileID-1])
			if v.SHA256 != hex.EncodeToString(sum[:]) {
				return errors.New("sender digest differs")
			}
		}
		e := p.r.Handle(b)
		if k == Data {
			once.Do(func() {
				p.out.amount.Store(DefaultHighWaterBytes)
				close(paused)
			})
		}
		return e
	}
	finished := make(chan error, 1)
	go func() { finished <- run(ctx, p, o, files) }()
	select {
	case <-paused:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case e := <-finished:
		t.Fatal("did not pause", e)
	case <-time.After(25 * time.Millisecond):
	}
	if got := p.r.Snapshot().BytesTransferred; got != ChunkPayloadSize {
		t.Fatal("unbounded queue", got)
	}
	p.out.amount.Store(DefaultLowWaterBytes)
	p.out.low()
	if e := <-finished; e != nil {
		t.Fatal(e)
	}
	for name, want := range map[string][]byte{"report.txt": []byte("old"), "report (1).txt": files[0], "empty": nil} {
		b, e := os.ReadFile(filepath.Join(p.dir, name))
		if e != nil || !bytes.Equal(b, want) {
			t.Fatal(name, e)
		}
	}
	for _, s := range []Progress{p.s.Snapshot(), p.r.Snapshot()} {
		if s.State != "complete" || s.FilesDone != 2 || s.BytesTransferred != int64(len(files[0])) {
			t.Fatal(s)
		}
	}
}

func TestCorruptCancelAndReject(t *testing.T) {
	for _, mode := range []string{"corrupt", "offset", "truncated", "cancel-sender", "cancel-receiver", "disconnect", "reject"} {
		t.Run(mode, func(t *testing.T) {
			ctx := timeout(t)
			p := newPipe(t, func(Offer) error {
				if mode == "reject" {
					return errors.New("declined")
				}
				return nil
			})
			o, files := fixture()
			if mode == "truncated" {
				files[0] = files[0][:len(files[0])-1]
			}
			var once sync.Once
			p.out.send = func(b []byte) error {
				k, _, _ := Inspect(b)
				if k == Data {
					switch mode {
					case "corrupt":
						b[len(b)-1] ^= 1
					case "offset":
						b[header+11]++
					}
				}
				e := p.r.Handle(b)
				if k == Data {
					once.Do(func() {
						switch mode {
						case "cancel-sender":
							p.out.amount.Store(DefaultHighWaterBytes)
							p.s.Cancel()
						case "cancel-receiver":
							p.out.amount.Store(DefaultHighWaterBytes)
							if err := p.r.Cancel(); err != nil {
								t.Error(err)
							}
						case "disconnect":
							if err := p.r.Disconnect(); err != nil {
								t.Error(err)
							}
							p.s.Cancel()
						}
					})
				}
				return e
			}
			if e := run(ctx, p, o, files); e == nil || errors.Is(e, context.DeadlineExceeded) {
				t.Fatal(e)
			}
			entries, e := os.ReadDir(p.dir)
			if e != nil || len(entries) != 0 {
				t.Fatal(entries, e)
			}
			if p.s.Snapshot().State != "failed" {
				t.Fatal("sender state")
			}
		})
	}
}

func TestOfferPaginationAndValidation(t *testing.T) {
	o := Offer{TransferID: 351, TargetKind: Clipboard}
	for i := range MaxFilesPerOffer {
		o.Files = append(o.Files, OfferFile{uint32(i), strings.Repeat("界", 80), 0})
	}
	pages, e := offerFrames(o)
	if e != nil || len(pages) < 2 {
		t.Fatal(len(pages), e)
	}
	accepted := false
	p := newPipe(t, func(got Offer) error {
		accepted = len(got.Files) == MaxFilesPerOffer
		return nil
	})
	p.r.t = &testLink{send: func([]byte) error { return nil }}
	if e = p.r.Handle(pages[1]); e == nil {
		t.Fatal("out-of-order offer")
	}
	for _, page := range pages {
		if len(page) > MaxWireMessageBytes {
			t.Fatal("oversized offer")
		}
		if e = p.r.Handle(page); e != nil {
			t.Fatal(e)
		}
	}
	if !accepted {
		t.Fatal("offer not assembled")
	}
	p.r.Disconnect()
	o.Files[2].FileID = o.Files[1].FileID
	if o.Validate() == nil {
		t.Fatal("duplicate ID")
	}
	o.Files = append(o.Files, OfferFile{})
	if o.Validate() == nil {
		t.Fatal("excess files")
	}
}
