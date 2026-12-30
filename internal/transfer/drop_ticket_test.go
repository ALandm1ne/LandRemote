package transfer

import (
	"errors"
	"io"
	"sync"
	"testing"
)

func TestTransferIDReservation(t *testing.T) {
	for _, viewer := range []bool{true, false} {
		ids := NewTransferIDs(viewer)
		const n = 100
		reserved := make(chan uint64, n)
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				id, err := ids.Reserve()
				if err != nil {
					t.Error(err)
				}
				reserved <- id
			})
		}
		wg.Wait()
		close(reserved)
		seen := make(map[uint64]bool)
		for id := range reserved {
			if seen[id] || id == 0 || id>>63 != 0 || (id&1 == 1) != viewer {
				t.Fatal("ID collision", id)
			}
			seen[id] = true
		}
		ids.counter.Store((1 << 62) - 2)
		if id, err := ids.Reserve(); err != nil || id>>63 != 0 {
			t.Fatal(id, err)
		}
		if id, err := ids.Reserve(); err == nil || id != 0 {
			t.Fatal("staging namespace overflow", id)
		}
	}
}

func ticketFixture() Offer {
	return Offer{TransferID: 3, TargetKind: DropTicket, Files: []OfferFile{{1, "file.txt", 0}, {2, "photo.png", 1}}}
}

func TestDropTicketValidation(t *testing.T) {
	if err := ticketFixture().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Offer){
		func(o *Offer) { o.TransferID = 4 }, func(o *Offer) { o.TransferID |= 1 << 63 },
		func(o *Offer) { o.DestDir = "elsewhere" }, func(o *Offer) { o.HasDropPoint = true },
		func(o *Offer) { o.DropX = -1 }, func(o *Offer) { o.DropY = 3 },
		func(o *Offer) { o.Files[0].FileID = 0 }, func(o *Offer) { o.Files[1].Name = "FILE.txt" },
		func(o *Offer) { o.Files[1].Name = "dir/name" }, func(o *Offer) { o.Files[0].Size = 1 << 40 },
	} {
		o := ticketFixture()
		mutate(&o)
		if o.Validate() == nil {
			t.Errorf("accepted invalid ticket: %+v", o)
		}
	}
}

type transactionSpy struct {
	disk
	claimed, finished, aborted, created int
	revoked                             bool
}

func (*transactionSpy) Resolve(Offer) (string, error) { panic("ticket used path resolution") }

func (s *transactionSpy) BeginReceive(Offer) (ReceiveTransaction, error) {
	s.claimed++
	return &transaction{store: s}, nil
}

type transaction struct{ store *transactionSpy }

func (tx *transaction) Create(f OfferFile) (*Incoming, error) {
	tx.store.created++
	return tx.store.disk.Create(tx.store.dir, f)
}
func (tx *transaction) Validate() error {
	if tx.store.revoked {
		return errors.New("revoked")
	}
	return nil
}
func (tx *transaction) Finish() error { tx.store.finished++; return nil }
func (tx *transaction) Abort() error  { tx.store.aborted++; return nil }

func TestDropTicketReceiver(t *testing.T) {
	for _, mode := range []string{"success", "unnegotiated", "declined", "accept failed", "ack failed", "revoked after first", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			p := newPipe(t, allow)
			spy := &transactionSpy{disk: disk{p.dir}}
			if mode != "unnegotiated" {
				p.r.store = spy
			}
			if mode == "declined" {
				p.r.approve = nil
			}
			p.r.t = &testLink{send: func(b []byte) error {
				k, _, _ := Inspect(b)
				if k == Accepted {
					if spy.claimed != 1 {
						t.Fatal("accepted before exclusive claim")
					}
					if mode == "accept failed" {
						return io.ErrClosedPipe
					}
				}
				if k == Ack {
					if mode == "ack failed" {
						return io.ErrClosedPipe
					}
					if mode == "revoked after first" {
						spy.revoked = true
					}
				}
				return p.s.Handle(b)
			}}
			if mode == "disconnect" {
				pages, err := offerFrames(ticketFixture())
				if err != nil {
					t.Fatal(err)
				}
				p.r.t = &testLink{send: func([]byte) error { return nil }}
				if err := p.r.Handle(pages[0]); err != nil {
					t.Fatal(err)
				}
				if err := p.r.TerminalDisconnect(); err != nil {
					t.Fatal(err)
				}
			} else {
				err := run(timeout(t), p, ticketFixture(), [][]byte{nil, {9}})
				if (err == nil) != (mode == "success") {
					t.Fatal(err)
				}
			}
			var claimed, finished, aborted, saved int
			switch mode {
			case "success":
				claimed, finished, saved = 1, 1, 2
			case "ack failed", "revoked after first":
				claimed, aborted, saved = 1, 1, 1
			case "accept failed", "disconnect":
				claimed, aborted = 1, 1
			}
			if spy.claimed != claimed || spy.finished != finished || spy.aborted != aborted ||
				spy.created != saved || len(p.r.SavedFiles()) != saved || p.r.Snapshot().FilesDone != saved {
				t.Fatalf("bad transaction: %+v, %+v", spy, p.r.Snapshot())
			}
		})
	}
}
