package dropwire

import (
	"crypto/sha256"
	"errors"
	"testing"

	"landremote/internal/clipboardwire"
)

func step(t *testing.T, s *Session, from Endpoint, op uint64, body Body) Event {
	t.Helper()
	b, err := Encode(1, op, s.sequence[from]+1, body)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Accept(from, b)
	if err != nil {
		t.Fatalf("unexpected rejection of %T: %v", body, err)
	}
	return e
}

func reject(t *testing.T, s *Session, from Endpoint, op uint64, body Body) {
	t.Helper()
	b, err := Encode(1, op, s.sequence[from]+1, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(from, b); !errors.Is(err, ErrProtocol) {
		t.Fatalf("accepted %T", body)
	}
	if s.active != nil || s.epoch != 0 {
		t.Fatal("channel not retired")
	}
}

func session(t *testing.T) *Session {
	t.Helper()
	s := NewSession(1)
	step(t, s, Host, 0, testGeometry)
	step(t, s, Host, 0, testPolicy)
	step(t, s, Viewer, 0, testPolicy)
	return s
}

func prepared(t *testing.T, route uint8) (*Session, Ready) {
	t.Helper()
	s := session(t)
	p := prep(t, testOffer, route)
	step(t, s, Viewer, 1, p)
	frames, err := clipboardwire.EncodeFileOffer(testOffer)
	if err != nil {
		t.Fatal(err)
	}
	e := step(t, s, Viewer, 1, OfferFrame(frames[0]))
	if e.Offer == nil {
		t.Fatal("missing assembled offer")
	}
	e.Offer.Entries[0].Size = 0 // must not change the session's range validation
	r := Ready{1, 1, 5, route, 1}
	step(t, s, Host, 1, r)
	return s, r
}

func committed(t *testing.T, route uint8) *Session {
	t.Helper()
	s, r := prepared(t, route)
	step(t, s, Viewer, 1, Commit(r))
	if !step(t, s, Viewer, 1, Commit(r)).Ignore {
		t.Fatal("duplicate commit")
	}
	return s
}

func TestSequenceAndDirection(t *testing.T) {
	for _, seq := range []uint64{1, 2, 4, 10} {
		s := session(t)
		b, err := Encode(1, 0, seq, testPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Accept(Host, b); err == nil {
			t.Errorf("accepted sequence %d", seq)
		}
	}
	reject(t, NewSession(2), Host, 0, testGeometry)
	reject(t, NewSession(1), Viewer, 0, testGeometry)
	p := prep(t, testOffer, RouteDirectory)
	reject(t, NewSession(1), Viewer, 1, p)
	reject(t, session(t), Host, 1, p)
	reject(t, session(t), Viewer, 3, p)
	s := session(t)
	step(t, s, Viewer, 1, p)
	reject(t, s, Host, 1, Ready{1, 1, 5, 1, 1}) // metadata not assembled
	for _, change := range []func(*Prepare){
		func(p *Prepare) { p.TargetGrant++ }, func(p *Prepare) { p.SourceGrant++ }, func(p *Prepare) { p.X = 0 },
		func(p *Prepare) { p.GeometryRevision++ }, func(p *Prepare) { p.SourceID++ }, func(p *Prepare) { p.CaptureSerial-- },
	} {
		q := p
		change(&q)
		reject(t, session(t), Viewer, 1, q)
	}
}

func TestOfferAndCommitMismatch(t *testing.T) {
	frames, err := clipboardwire.EncodeFileOffer(testOffer)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{4, 51, 52, 84, 85} {
		b := append([]byte(nil), frames[0]...)
		b[index]++
		if OfferFrame(b).Validate() != nil {
			continue
		}
		s := session(t)
		step(t, s, Viewer, 1, prep(t, testOffer, 3))
		reject(t, s, Viewer, 1, OfferFrame(b))
	}
	for _, change := range []func(*Ready){
		func(r *Ready) { r.TransferID += 2 }, func(r *Ready) { r.TargetGrant++ },
		func(r *Ready) { r.SourceGrant++ }, func(r *Ready) { r.Route = RouteDirectory },
	} {
		s, r := prepared(t, RouteVirtualOLE)
		change(&r)
		reject(t, s, Viewer, 1, Commit(r))
	}
	reject(t, committed(t, RouteDirectory), Host, 1, ContentOpen{1, 1})
	reject(t, committed(t, RouteVirtualOLE), Host, 1, DiskRoute{5, 1, 15000})
	reject(t, committed(t, RouteDirectory), Host, 1, DiskRoute{7, 1, 15000})
}

func TestPolicyAndGeometryRevocation(t *testing.T) {
	s, r := prepared(t, RouteDirectory)
	if !step(t, s, Host, 0, GeometryInvalidate{1, 3, 6}).Ignore {
		t.Error("old invalidation")
	}
	if step(t, s, Host, 0, GeometryInvalidate{2, 3, 6}).CancelOperation != 1 {
		t.Error("missing cancellation")
	}
	if !step(t, s, Viewer, 1, Commit(r)).Ignore {
		t.Error("commit after invalidation")
	}
	reject(t, s, Host, 0, testGeometry)

	s = committed(t, RouteVirtualOLE)
	step(t, s, Host, 1, ContentOpen{1, 1})
	if step(t, s, Viewer, 0, Policy{2, 1, 0}).CancelOperation != 1 {
		t.Error("missing grant cancellation")
	}
	step(t, s, Viewer, 0, Policy{3, 2, 15})
	if !step(t, s, Host, 1, testRequest).Ignore {
		t.Error("old pull reactivated")
	}
	reject(t, s, Viewer, 0, testPolicy)
	s = session(t)
	step(t, s, Host, 0, Policy{2, 2, FilesAllowed | OrdinaryDesktop | DirectoryDropAllowed})
	p := prep(t, testOffer, RouteVirtualOLE)
	p.TargetGrant = 2
	reject(t, s, Viewer, 1, p)
}

func opened(t *testing.T) *Session {
	t.Helper()
	s := committed(t, RouteVirtualOLE)
	step(t, s, Host, 1, ContentOpen{1, 1})
	return s
}

func TestContentOpenAndRangeScope(t *testing.T) {
	r := testRequest
	resp := clipboardwire.FileContentPullResp{FileContentPullReq: r, SHA256: sha256.Sum256([]byte{42})}
	chunk := clipboardwire.FileContentPullChunk{FileContentPullReq: r, Data: []byte{42}}
	s := opened(t)
	step(t, s, Host, 1, r)
	step(t, s, Viewer, 1, resp)
	step(t, s, Viewer, 1, chunk)
	if !step(t, s, Viewer, 1, chunk).Ignore {
		t.Fatal("late chunk escaped")
	}
	reject(t, s, Host, 1, r)
	reject(t, committed(t, RouteVirtualOLE), Host, 1, r)
	reject(t, opened(t), Host, 1, ContentOpen{1, 2})
	reject(t, opened(t), Viewer, 1, r)
	reject(t, opened(t), Host, 3, r)
	reject(t, opened(t), Viewer, 1, resp)
	s = opened(t)
	step(t, s, Host, 1, r)
	reject(t, s, Viewer, 1, chunk)
	s = opened(t)
	step(t, s, Host, 1, r)
	step(t, s, Viewer, 1, resp)
	reject(t, s, Viewer, 1, resp)
	s = opened(t)
	step(t, s, Host, 1, r)
	step(t, s, Host, 1, clipboardwire.FileContentPullCancel{FileContentPullReq: r, Code: clipboardwire.CodeTimeout})
	if !step(t, s, Viewer, 1, resp).Ignore {
		t.Fatal("late response escaped")
	}
	changed := r
	changed.OfferID.Generation++
	reject(t, opened(t), Host, 1, changed)
	changed = r
	changed.Length++
	reject(t, opened(t), Host, 1, changed)
	s = opened(t)
	for i := range clipboardwire.MaxFileRequests {
		r.RequestID = uint64(i + 1)
		step(t, s, Host, 1, r)
	}
	r.RequestID++
	reject(t, s, Host, 1, r)
}

func TestHighWaterAfterTerminalEviction(t *testing.T) {
	p := prep(t, testOffer, RouteDirectory)
	rejected := Result{State: StateRejected, Reason: ReasonBusy}
	s := session(t)
	for i := uint64(1); i <= 129; i += 2 {
		p.TransferID = i
		step(t, s, Viewer, i, p)
		step(t, s, Host, i, rejected)
	}
	if !step(t, s, Host, 3, rejected).Ignore {
		t.Fatal("repeated terminal")
	}
	p.TransferID = 131
	reject(t, s, Viewer, 1, p)
}
