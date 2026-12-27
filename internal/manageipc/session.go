package manageipc

import (
	"io"
	"math"
	"sync"
)

// Session is bound to one authenticated connection. Each direction has a
// single contiguous sequence space shared by requests and replies.
type Session struct {
	readMu, writeMu             sync.Mutex
	mu                          sync.Mutex
	channel                     Channel
	connection, service, worker string
	persistent, closed          bool
	dirs                        [2]streamState
}

type streamState struct {
	last        uint64
	pending     Rule
	operationID string
}

func NewSession(h Hello, w Welcome, persistent bool) (*Session, error) {
	if !h.valid() || !w.valid() || h.Channel != w.Channel || h.ClientNonce != w.ClientNonce || h.InstallationID != w.InstallationID {
		return nil, ErrInvalidBinding
	}
	return &Session{channel: h.Channel, connection: w.ConnectionID, service: w.ServiceEpoch, worker: w.WorkerEpoch, persistent: persistent}, nil
}

// Close invalidates future frames. The transport owns cancellation and joining
// outstanding I/O before it releases the pipe.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *Session) next(d Direction, reply bool) (uint64, Rule, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || (d != ToServer && d != ToClient) {
		return 0, Rule{}, "", ErrInvalidBinding
	}
	dir := s.dirs[d-1]
	if dir.last == math.MaxUint64 || !s.persistent && dir.last != 0 {
		return 0, Rule{}, "", ErrSequence
	}
	pending := s.dirs[ToClient-d]
	if reply {
		if pending.pending.Operation == "" {
			return 0, Rule{}, "", ErrSequence
		}
		return dir.last + 1, pending.pending, pending.operationID, nil
	}
	if dir.pending.Operation != "" {
		return 0, Rule{}, "", ErrPending
	}
	return dir.last + 1, Rule{}, "", nil
}

func (s *Session) advance(d Direction, seq uint64, request Rule, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := &s.dirs[d-1]
	if s.closed || seq == 0 || dir.last != seq-1 {
		return ErrSequence
	}
	dir.last = seq
	if request.Operation != "" {
		dir.pending, dir.operationID = request, id
	} else {
		other := &s.dirs[ToClient-d]
		other.pending, other.operationID = Rule{}, ""
	}
	return nil
}

func (s *Session) command(d Direction, q Request, expected uint64) (Command, error) {
	if q.Version != Version || q.ConnectionID != s.connection || q.ServiceEpoch != s.service {
		return Command{}, ErrInvalidBinding
	}
	if q.Sequence != expected {
		return Command{}, ErrSequence
	}
	rule, ok := Lookup(s.channel, d, q.Operation)
	if !ok {
		return Command{}, ErrAccessDenied
	}
	if err := rule.validateMutation(q); err != nil {
		return Command{}, err
	}
	if rule.WorkerBound && (s.worker == "" || q.WorkerEpoch != s.worker) || !rule.WorkerBound && q.WorkerEpoch != "" {
		return Command{}, ErrInvalidBinding
	}
	if rule.Scope == ExactSession && !ValidID(q.TargetSession) || rule.Scope != ExactSession && q.TargetSession != "" {
		return Command{}, ErrInvalidBinding
	}
	if !validObject(q.Body) {
		return Command{}, ErrInvalidFrame
	}
	body, err := rule.decode(q.Body)
	if err != nil {
		return Command{}, err
	}
	if a, ok := body.(ApprovalRequest); ok {
		target, registered := Lookup(Admin, ToServer, a.Operation)
		if !registered || !target.Approval || target.Operation == "approval.commit" {
			return Command{}, ErrAccessDenied
		}
	}
	q.Body = nil
	return Command{Request: q, Rule: rule, Body: body}, nil
}

func (s *Session) ReadRequest(r io.Reader, d Direction) (Command, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	seq, _, _, err := s.next(d, false)
	if err != nil {
		return Command{}, err
	}
	q, err := readRequest(r, s.channel, d)
	if err != nil {
		s.Close()
		return Command{}, err
	}
	c, err := s.command(d, q, seq)
	if err == nil {
		err = s.advance(d, seq, c.Rule, q.OperationID)
	}
	if err != nil {
		s.Close()
		return Command{}, err
	}
	return c, nil
}

func (s *Session) WriteRequest(w io.Writer, d Direction, q Request) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	seq, _, _, err := s.next(d, false)
	if err != nil {
		return err
	}
	if q.Version == 0 {
		q.Version = Version
	}
	if q.ConnectionID == "" {
		q.ConnectionID = s.connection
	}
	if q.ServiceEpoch == "" {
		q.ServiceEpoch = s.service
	}
	if q.Sequence == 0 {
		q.Sequence = seq
	}
	rule, ok := Lookup(s.channel, d, q.Operation)
	if !ok {
		return ErrAccessDenied
	}
	if rule.WorkerBound && q.WorkerEpoch == "" {
		q.WorkerEpoch = s.worker
	}
	if q.Body == nil {
		q.Body = []byte("{}")
	}
	if len(q.Body) > rule.RequestLimit {
		return ErrFrameTooLarge
	}
	c, err := s.command(d, q, seq)
	if err != nil {
		return err
	}
	if err = s.advance(d, seq, c.Rule, q.OperationID); err != nil {
		return err
	}
	if err = writeFrame(w, c.Rule.RequestLimit, q); err != nil {
		s.Close()
	}
	return err
}

func (s *Session) checkReply(p Reply, seq uint64, r Rule, id string) error {
	if p.Version != Version || p.ConnectionID != s.connection || p.ServiceEpoch != s.service ||
		p.Operation != r.Operation || p.OperationID != id {
		return ErrInvalidBinding
	}
	if p.Sequence != seq {
		return ErrSequence
	}
	if !validCode(p.Code) || p.Applied && !p.Committed || p.RuntimeReady && !p.Applied {
		return ErrInvalidFrame
	}
	if b := p.Body; b.RouteID != "" || b.RouteToken != "" {
		if p.Code != "ok" || p.Operation != "viewer.open" || !ValidID(b.RouteID) || !ValidNonce(b.RouteToken) {
			return ErrAccessDenied
		}
	}
	if p.Body.ApprovalID != "" && !ValidID(p.Body.ApprovalID) || p.Body.Digest != "" && !validHex(p.Body.Digest, 32) {
		return ErrInvalidFrame
	}
	return nil
}

func (s *Session) ReadReply(r io.Reader, d Direction) (Reply, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	seq, rule, id, err := s.next(d, true)
	if err != nil {
		return Reply{}, err
	}
	var p Reply
	err = readFrame(r, rule.ReplyLimit, &p)
	if err == nil {
		err = s.checkReply(p, seq, rule, id)
	}
	if err == nil {
		err = s.advance(d, seq, Rule{}, "")
	}
	if err != nil {
		s.Close()
		return Reply{}, err
	}
	return p, nil
}

func (s *Session) WriteReply(w io.Writer, d Direction, p Reply) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	seq, rule, id, err := s.next(d, true)
	if err != nil {
		return err
	}
	if p.Version == 0 {
		p.Version = Version
	}
	if p.ConnectionID == "" {
		p.ConnectionID = s.connection
	}
	if p.ServiceEpoch == "" {
		p.ServiceEpoch = s.service
	}
	if p.Sequence == 0 {
		p.Sequence = seq
	}
	if err = s.checkReply(p, seq, rule, id); err != nil {
		return err
	}
	if err = s.advance(d, seq, Rule{}, ""); err != nil {
		return err
	}
	if err = writeFrame(w, rule.ReplyLimit, p); err != nil {
		s.Close()
	}
	return err
}
