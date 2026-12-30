package transfer

import (
	"crypto/sha256"
	"errors"
	"hash"
	"io"
)

// TempFile publishes its contents atomically without replacing an existing file.
// Abort must be safe after a failed publish.
type TempFile interface {
	io.Writer
	Publish() (savedName string, err error)
	Abort() error
}

// Terminal cleanup categories can be reported without exposing local paths.
var (
	ErrTempUnremoved = errors.New("temporary file was not removed")
	ErrTempClose     = errors.New("local temporary file or directory handle close failed")
)

type FileStore interface {
	Resolve(Offer) (directory string, err error)
	Create(directory string, file OfferFile) (*Incoming, error)
}

// TransactionalStore is an opt-in, per-session capability. BeginReceive must
// exclusively consume a matching reservation before the receiver sends Accepted.
// Resolve must also reject reserved IDs used with any other target kind.
type TransactionalStore interface {
	BeginReceive(Offer) (ReceiveTransaction, error)
}

// ReceiveTransaction owns one pinned destination for the whole group. Abort
// may remove partial files only, never a successful publication.
type ReceiveTransaction interface {
	Create(OfferFile) (*Incoming, error)
	Validate() error
	Finish() error
	Abort() error
}

type Incoming struct {
	temp          TempFile
	size, written int64
	hash          hash.Hash
	closed        bool
}

func NewIncoming(temp TempFile, size int64) *Incoming {
	return &Incoming{temp: temp, size: size, hash: sha256.New()}
}

func (f *Incoming) Write(p []byte) (int, error) {
	if f.closed || int64(len(p)) > f.size-f.written {
		return 0, errors.Join(errors.New("excess or closed file data"), f.Abort())
	}
	n, e := f.temp.Write(p)
	f.hash.Write(p[:n])
	f.written += int64(n)
	if e == nil && n != len(p) {
		e = io.ErrShortWrite
	}
	if e != nil {
		e = errors.Join(e, f.Abort())
	}
	return n, e
}

func (f *Incoming) Commit(size int64, sum [32]byte) (string, error) {
	if f.closed {
		return "", errors.New("file closed")
	}
	if f.written != size || size != f.size || [32]byte(f.hash.Sum(nil)) != sum {
		return "", errors.Join(errors.New("file size or SHA-256 mismatch"), f.Abort())
	}
	name, e := f.temp.Publish()
	// A backend reporting a close error after successful rename has already
	// committed the file. Preserve the evidence and never attempt deletion.
	if name != "" && errors.Is(e, ErrTempClose) {
		f.closed = true
		return name, e
	}
	if e != nil {
		return "", errors.Join(e, f.Abort())
	}
	f.closed = true
	return name, nil
}

func (f *Incoming) Abort() error {
	if f.closed {
		return nil
	}
	err := f.temp.Abort()
	if err == nil {
		f.closed = true
	}
	return err
}

// TerminalAbort is the last owner's one remaining attempt after Abort failed.
// A backend with raw handles must release them even if removal still fails.
func (f *Incoming) TerminalAbort() error {
	if f.closed {
		return nil
	}
	f.closed = true
	if t, ok := f.temp.(interface{ TerminalAbort() error }); ok {
		return t.TerminalAbort()
	}
	if err := f.temp.Abort(); err != nil {
		return errors.Join(ErrTempUnremoved, err)
	}
	return nil
}
