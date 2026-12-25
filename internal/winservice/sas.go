package winservice

import (
	"errors"
	"fmt"
	"sync"
)

type SASBackend interface {
	ReadPolicy() (value uint32, exists bool, err error)
	WritePolicy(uint32) error
	DeletePolicy() error
	SendSAS(asUser bool) error
	Audit(event string)
}

// PolicyJournal must durably record the original state before Save returns.
// Each policy store has a single controller/writer. A new controller uses
// the same journal to reconcile an interrupted call before sending again.
type PolicyJournal interface {
	Load() (originalExisted, pending bool, err error)
	Save(originalExisted bool) error
	Clear() error
}

type SASController struct {
	Backend              SASBackend
	Journal              PolicyJournal
	AllowTemporaryPolicy bool
	mu                   sync.Mutex
}

func (s *SASController) Reconcile() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reconcile()
}

func (s *SASController) reconcile() (err error) {
	if s.Backend == nil {
		return errors.New("missing SAS backend")
	}
	if s.Journal == nil {
		return nil
	}
	originalExisted, pending, err := s.Journal.Load()
	if err != nil {
		return fmt.Errorf("read SAS recovery journal: %w", err)
	}
	if !pending {
		return nil
	}
	defer func() {
		if err != nil {
			s.Backend.Audit("SAS policy restoration failed: " + err.Error())
		}
	}()
	value, exists, err := s.Backend.ReadPolicy()
	if err != nil {
		return err
	}
	switch {
	case exists == originalExisted && (!exists || value == 0):
		// The process may have stopped just before mutation or journal cleanup.
	case exists && value == 1:
		if originalExisted {
			err = s.Backend.WritePolicy(0)
		} else {
			err = s.Backend.DeletePolicy()
		}
		if err != nil {
			return fmt.Errorf("restore SAS policy: %w", err)
		}
	default:
		return errors.New("SAS policy changed externally during temporary grant")
	}
	if err := s.Journal.Clear(); err != nil {
		return fmt.Errorf("clear SAS recovery journal: %w", err)
	}
	s.Backend.Audit("SAS policy restored")
	return nil
}

func (s *SASController) Send() (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reconcile(); err != nil {
		return err
	}
	value, exists, err := s.Backend.ReadPolicy()
	if err != nil {
		return err
	}
	if !exists || value == 0 {
		if !s.AllowTemporaryPolicy || s.Journal == nil {
			return errors.New("temporary SAS policy disabled or missing recovery journal")
		}
		if err := s.Journal.Save(exists); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, s.reconcile()) }()
		s.Backend.Audit("setting temporary SAS policy")
		if err := s.Backend.WritePolicy(1); err != nil {
			return fmt.Errorf("set temporary SAS policy: %w", err)
		}
	} else if value != 1 && value != 3 {
		return fmt.Errorf("service SAS disabled by policy %d", value)
	}
	s.Backend.Audit("requesting service SAS")
	return s.Backend.SendSAS(false)
}
