package transfer

import "sync"

type Progress struct {
	TransferID                   uint64
	Direction, State             string
	FilesTotal, FilesDone        int
	BytesTotal, BytesTransferred int64
	CurrentFile, Error           string
}

type progress struct {
	mu sync.RWMutex
	p  Progress
}

func (s *progress) Snapshot() Progress {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.p
}

func (s *progress) change(fn func(*Progress)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.p)
}

func (s *progress) start(o Offer, dir string) {
	s.change(func(p *Progress) {
		*p = Progress{TransferID: o.TransferID, Direction: dir, State: "offered", FilesTotal: len(o.Files)}
		for _, f := range o.Files {
			p.BytesTotal += f.Size
		}
	})
}

func (s *progress) fail(err error) {
	s.change(func(p *Progress) {
		p.State = "failed"
		p.Error = err.Error()
	})
}
