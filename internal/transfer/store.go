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

type FileStore interface {
	Resolve(Offer) (directory string, err error)
	Create(directory string, file OfferFile) (*Incoming, error)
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
