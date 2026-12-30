package transfer

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"unicode/utf8"
)

type Receiver struct {
	progress
	mu        sync.Mutex
	t         Transport
	store     FileStore
	tx        ReceiveTransaction
	approve   func(Offer) error
	id        uint64
	pageTotal uint32
	pages     []byte
	offer     Offer
	dir       string
	index     int
	current   *Incoming
	offset    int64
	saved     []SavedFile
}

// SavedFile is local completion evidence, including collision-resolved names.
type SavedFile struct {
	TransferID      uint64
	FileID          uint32
	Directory, Name string
}

// SavedFiles returns files already committed for the most recent offer.
func (r *Receiver) SavedFiles() []SavedFile {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SavedFile(nil), r.saved...)
}

// approve is a receiver-side authorization decision; nil denies all offers.
// Handle, Cancel and Disconnect serialize file operations. Callbacks must not
// synchronously reenter this receiver.
func NewReceiver(t Transport, store FileStore, approve func(Offer) error) *Receiver {
	return &Receiver{t: t, store: store, approve: approve}
}

func (r *Receiver) clear() error {
	if r.tx != nil {
		var err error
		if r.current != nil {
			if err = r.current.Abort(); err != nil {
				err = errors.Join(err, r.current.TerminalAbort())
			}
		}
		err = errors.Join(err, r.tx.Abort())
		r.reset()
		return err
	}
	if r.current != nil {
		if err := r.current.Abort(); err != nil {
			return err
		}
	}
	r.reset()
	return nil
}

func (r *Receiver) reset() {
	r.tx = nil
	r.current = nil
	r.id = 0
	r.pageTotal = 0
	r.pages = nil
	r.offer = Offer{}
	r.dir = ""
	r.index = 0
	r.offset = 0
}

func (r *Receiver) Disconnect() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disconnect()
}

func (r *Receiver) disconnect() error {
	if r.id != 0 {
		r.fail(errors.New("disconnected"))
	}
	return r.clear()
}

// TerminalDisconnect is for the final disk worker exit only. A failed
// ordinary disconnect gets one bounded retry and cannot retain ownership.
func (r *Receiver) TerminalDisconnect() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if first := r.disconnect(); first != nil {
		var err error
		if r.current != nil {
			err = r.current.TerminalAbort()
		}
		r.reset()
		return errors.Join(first, err)
	}
	return nil
}

func (r *Receiver) Cancel() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id == 0 {
		return nil
	}
	id := r.id
	r.fail(errors.New("cancelled"))
	return errors.Join(r.clear(), sendControl(r.t, Cancelled, id, Cancel{id, "receiver cancelled"}))
}

func (r *Receiver) Handle(b []byte) (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, id, e := Inspect(b)
	if e != nil {
		id := r.id
		r.fail(e)
		e = errors.Join(e, r.clear())
		if id != 0 {
			e = errors.Join(e, sendControl(r.t, Cancelled, id, Cancel{id, "invalid frame"}))
		}
		return e
	}
	if r.id != 0 && r.id != id {
		if k == OfferPage {
			return sendControl(r.t, Rejected, id, Reject{id, "receiver busy"})
		}
		return malformed
	}
	defer func() {
		if err != nil && r.id == id {
			r.fail(err)
			err = errors.Join(err, r.clear(), sendControl(r.t, Cancelled, id, Cancel{id, "invalid or failed transfer"}))
		}
	}()
	if k == Cancelled {
		var c Cancel
		if e := decodeControl(b, id, &c, &c.TransferID); e != nil {
			return e
		}
		if r.id == id {
			r.fail(remoteError(c.Reason))
			return r.clear()
		}
		return nil
	}
	if k == OfferPage {
		return r.page(id, b[header:])
	}
	if r.id == 0 || r.index >= len(r.offer.Files) {
		return malformed
	}
	f := r.offer.Files[r.index]
	if r.tx != nil {
		if e := r.tx.Validate(); e != nil {
			return e
		}
	}
	if r.current == nil {
		if r.tx != nil {
			r.current, e = r.tx.Create(f)
		} else {
			r.current, e = r.store.Create(r.dir, f)
		}
		if e != nil {
			return e
		}
		r.change(func(p *Progress) {
			p.State = "receiving"
			p.CurrentFile = f.Name
		})
	}
	switch k {
	case Data:
		p := b[header:]
		if len(p) <= 12 || len(p) > 12+ChunkPayloadSize || binary.BigEndian.Uint32(p) != f.FileID || binary.BigEndian.Uint64(p[4:]) != uint64(r.offset) {
			return malformed
		}
		n, e := r.current.Write(p[12:])
		if e != nil {
			return e
		}
		r.offset += int64(n)
		r.change(func(p *Progress) { p.BytesTransferred += int64(n) })
		return nil
	case Done:
		var d FileDone
		if e := decodeControl(b, id, &d, &d.TransferID); e != nil {
			return e
		}
		sum, e := hex.DecodeString(d.SHA256)
		if d.FileID != f.FileID || e != nil || len(sum) != 32 {
			return malformed
		}
		name, e := r.current.Commit(d.Size, [32]byte(sum))
		if e != nil && name == "" {
			return e
		}
		r.current = nil
		r.saved = append(r.saved, SavedFile{id, f.FileID, r.dir, name})
		r.index++
		r.offset = 0
		r.change(func(p *Progress) { p.FilesDone++ })
		if e != nil {
			return e
		}
		if e = sendControl(r.t, Ack, id, FileAck{TransferID: id, FileID: f.FileID, SavedName: name, OK: true}); e != nil {
			return e
		}
		if r.index == len(r.offer.Files) {
			if r.tx != nil {
				if e = r.tx.Finish(); e != nil {
					return e
				}
				r.tx = nil
			}
			if e = sendControl(r.t, Completed, id, Complete{TransferID: id, OK: true}); e != nil {
				return e
			}
			r.change(func(p *Progress) {
				p.State = "complete"
				p.CurrentFile = ""
			})
			return r.clear()
		}
		return nil
	}
	return malformed
}

func (r *Receiver) page(id uint64, p []byte) error {
	if r.id == 0 {
		r.id = id
		r.saved = nil
	}
	if r.offer.TransferID != 0 || len(p) <= 8 || len(p) > 8+ChunkPayloadSize {
		return malformed
	}
	total := binary.BigEndian.Uint32(p)
	off := binary.BigEndian.Uint32(p[4:])
	if total > maxOfferBytes || off >= total || int(off) != len(r.pages) || len(p)-8 != min(int(total-off), ChunkPayloadSize) {
		return malformed
	}
	if r.pages == nil {
		r.pageTotal = total
		r.pages = make([]byte, 0, total)
	}
	if r.pageTotal != total {
		return malformed
	}
	r.pages = append(r.pages, p[8:]...)
	if len(r.pages) != int(total) {
		return nil
	}
	var o Offer
	if !utf8.Valid(r.pages) {
		return malformed
	}
	if e := json.Unmarshal(r.pages, &o); e != nil {
		return e
	}
	r.pages = nil
	if o.TransferID != id {
		return malformed
	}
	if e := o.Validate(); e != nil {
		return e
	}
	r.start(o, "receive")
	reject := func(e error) error {
		r.fail(e)
		return errors.Join(r.clear(), sendControl(r.t, Rejected, id, Reject{id, "offer declined"}))
	}
	if r.approve == nil {
		return reject(errors.New("approval required"))
	}
	if e := r.approve(o); e != nil {
		return reject(e)
	}
	if o.TargetKind == DropTicket {
		store, ok := r.store.(TransactionalStore)
		if !ok {
			return reject(errors.New("drop tickets not negotiated"))
		}
		tx, e := store.BeginReceive(o)
		if e != nil {
			return reject(e)
		}
		if tx == nil {
			return reject(errors.New("missing drop transaction"))
		}
		r.tx = tx
		if e = tx.Validate(); e != nil {
			return reject(e)
		}
	} else {
		dir, e := r.store.Resolve(o)
		if e != nil {
			return reject(e)
		}
		r.dir = dir
	}
	r.offer = o
	return sendControl(r.t, Accepted, id, Accept{TransferID: id})
}
