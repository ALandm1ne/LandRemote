package dropwire

import "testing"

func TestConnectionLostAtCommit(t *testing.T) {
	s, _ := prepared(t, RouteDirectory)
	if id, r := s.Close(); id != 1 || r.State != StateFailed {
		t.Fatalf("before commit %d %+v", id, r)
	}
	for _, route := range []uint8{RouteDirectory, RouteVirtualOLE} {
		s := committed(t, route)
		if id, r := s.Close(); id != 1 || r.State != StateUnknown || r.Route != route || r.Validate() != nil {
			t.Fatalf("after commit %d %+v", id, r)
		}
		if id, _ := s.Close(); id != 0 {
			t.Fatal("duplicate terminal outcome")
		}
		reject(t, s, Host, 0, testPolicy)
	}
	s = opened(t)
	event, err := s.Accept(Host, nil)
	if err != ErrProtocol || event.CancelOperation != 1 || event.Body.(Result).State != StateUnknown {
		t.Fatalf("malformed after commit %+v %v", event, err)
	}
}

func TestEvidenceAndTerminalResults(t *testing.T) {
	accepted := Result{
		State: StateAccepted, Route: RouteVirtualOLE,
		Effect: EffectCopy, HRESULT: 0x00040100,
		EvidenceFlags: EvidenceEnteredOLE | EvidenceDropAccepted,
	}
	extracting := accepted
	extracting.State = StateExtracting
	extracting.EvidenceFlags |= EvidenceStreamIssued | EvidenceBytesProvided
	extracting.BytesProvided = 10 // rereads do not prove coverage
	complete := extracting
	complete.State, complete.DeliveredFiles = StateCompleted, 1
	complete.EvidenceFlags |= EvidenceFullContentCoverage

	s := opened(t)
	step(t, s, Host, 1, accepted)
	step(t, s, Host, 1, extracting)
	step(t, s, Host, 1, ExtractDone(complete))
	if !step(t, s, Host, 1, ExtractDone(complete)).Ignore {
		t.Error("duplicate terminal delivered")
	}
	lost := complete
	lost.State, lost.Reason = StateUnknown, ReasonResultUnknown
	reject(t, s, Host, 1, ExtractDone(lost))

	step(t, opened(t), Host, 1, complete) // synchronous completion
	noBytes := complete
	noBytes.BytesProvided = 0
	noBytes.EvidenceFlags &^= EvidenceBytesProvided
	reject(t, opened(t), Host, 1, noBytes)
	reject(t, opened(t), Host, 1, ExtractDone(complete))
	reject(t, committed(t, RouteVirtualOLE), Host, 1, complete)
	s = opened(t)
	step(t, s, Host, 1, extracting)
	reject(t, s, Host, 1, ExtractDone{State: StateUnknown, Route: RouteVirtualOLE, Reason: ReasonTimeout})
	s = opened(t)
	step(t, s, Host, 1, extracting)
	complete.BytesProvided--
	reject(t, s, Host, 1, ExtractDone(complete))
}

func TestCancelDoesNotProveRollback(t *testing.T) {
	s := committed(t, RouteDirectory)
	step(t, s, Host, 1, DiskRoute{5, 1, 15000})
	if step(t, s, Viewer, 1, Cancel{ReasonCancelledByUser}).CancelOperation != 1 {
		t.Fatal("missing cancellation")
	}
	r := Result{State: StateCompleted, Route: RouteDirectory, DeliveredFiles: 1, EvidenceFlags: EvidenceDiskPublishStarted | EvidenceDiskPublished}
	step(t, s, Host, 1, r)
	reject(t, committed(t, RouteDirectory), Host, 1, r)
	reject(t, committed(t, RouteVirtualOLE), Host, 1, r)
	r.State = StatePartial
	s = committed(t, RouteDirectory)
	step(t, s, Host, 1, DiskRoute{5, 1, 15000})
	reject(t, s, Host, 1, r)
}

func TestInvalidResults(t *testing.T) {
	for _, bad := range []Result{
		{}, {State: 10}, {State: StateUnknown}, {State: StateFailed, Reason: 24},
		{State: StateCancelled, Route: 3}, {State: StateCancelled, Effect: 2},
		{State: StateUnknown, Route: RouteVirtualOLE, EvidenceFlags: 1 << 9},
		{State: StateCompleted, Route: RouteVirtualOLE, DeliveredFiles: 1, BytesProvided: 5,
			EvidenceFlags: EvidenceEnteredOLE | EvidenceDropAccepted | EvidenceStreamIssued | EvidenceBytesProvided},
		{State: StatePartial, Route: RouteVirtualOLE},
		{State: StateAccepted, Route: RouteVirtualOLE, Effect: EffectCopy},
		{State: StateAccepted, Route: RouteDirectory},
		{State: StateCompleted, Route: RouteDirectory, DeliveredFiles: 1, EvidenceFlags: EvidenceDiskPublished},
		{State: StateFailed, Route: RouteDirectory, DeliveredFiles: 1, EvidenceFlags: EvidenceDiskPublishStarted | EvidenceDiskPublished},
		{State: StateRejected, Route: RouteDirectory, EvidenceFlags: EvidenceEnteredOLE},
	} {
		if bad.Validate() == nil {
			t.Errorf("accepted invalid result %+v", bad)
		}
	}
}
