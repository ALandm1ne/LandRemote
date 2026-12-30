package windrop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
	"landremote/internal/wintransfer"
)

func TestInvalidGeometryNeverFallsBack(t *testing.T) {
	r := request(t)
	r.Prepare.AllowedRoutes |= dropwire.RouteDirectory
	for _, ready := range []bool{false, true} {
		target, err := Resolve(&wintransfer.UserContext{}, wintransfer.NewFrameHistory(r.Epoch), r.Epoch, r.Prepare, ready, true)
		if target != nil || !errors.Is(err, wintransfer.ErrStaleDropGeometry) {
			t.Fatalf("invalid geometry reached delivery %#v %v", target, err)
		}
	}
}

type probeTarget struct {
	changed atomic.Bool
	run     func(*operation)
}

func (*probeTarget) identity() LocalTarget {
	return LocalTarget{Root: 1, Window: 2, Hit: 3, ProcessID: 4, GeometryRev: 5}
}
func (t *probeTarget) valid() bool       { return !t.changed.Load() }
func (t *probeTarget) drag(o *operation) { t.run(o) }
func (*probeTarget) close()              {}

type testSource func(context.Context, clipboardwire.FileContentPullReq) ([]byte, error)

func (f testSource) Pull(ctx context.Context, p clipboardwire.FileContentPullReq) ([]byte, error) {
	return f(ctx, p)
}

func request(t *testing.T) PrepareRequest {
	t.Helper()
	r := PrepareRequest{
		Epoch: 9, Operation: 1,
		Prepare: dropwire.Prepare{SourceGrant: 2, TargetGrant: 3, SourceID: 4, GeometryRevision: 5, CaptureSerial: 6,
			TransferID: 7, AllowedRoutes: dropwire.RouteVirtualOLE, AllowedEffects: dropwire.EffectCopy},
		Offer: clipboardwire.FileOffer{
			OfferID: clipboardwire.Ref{Origin: [16]byte{1}, UpdateID: 1, Generation: 1},
			Entries: []clipboardwire.FileDescriptorEntry{{Name: "sample.txt", Size: 6}},
		},
		LeaseDeadline: time.Now().Add(10 * time.Minute),
		Source:        testSource(func(context.Context, clipboardwire.FileContentPullReq) ([]byte, error) { return []byte("sample"), nil }),
		Current:       func() bool { return true },
		ApproveTarget: func(t LocalTarget) bool { return t.Window == 2 && t.Hit == 3 && t.GeometryRev == 5 },
		ContentOpen:   func(v dropwire.ContentOpen) bool { return v.TargetGrant == 3 && v.ExtractionGeneration == 1 },
	}
	if err := r.Prepare.BindOffer(r.Offer); err != nil {
		t.Fatal(err)
	}
	return r
}

func dragging(t *testing.T) *operation {
	t.Helper()
	o := newOperation(request(t), time.Now())
	o.target = &probeTarget{}
	o.phase = armed
	t.Cleanup(func() { o.stop(dropwire.ReasonAgentExit, ErrClosed) })
	if !o.enter() {
		t.Fatal("valid drag refused")
	}
	return o
}

func authorize(t *testing.T, o *operation) {
	t.Helper()
	if o.callback(enterTarget, 0, 2) != keepDragging || o.callback(queryContinue, 0, 3) != dropNow || !o.canAccess(false) {
		t.Fatal("could not commit a valid drag")
	}
}

func TestExplicitGestureOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		event, keys uint32
		window      uintptr
	}{
		{"escape", cancelObserved, 0, 0}, {"modifier", queryContinue, 5, 3}, {"other-button", queryContinue, 2, 3},
		{"unknown", 99, 0, 0}, {"wrong-child", queryContinue, 0, 4}, {"wrong-window", enterTarget, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := dragging(t)
			if !o.canAccess(true) || o.canAccess(false) || o.asyncStart() {
				t.Fatal("content exposed during probe")
			}
			if o.callback(enterTarget, 0, 2) != keepDragging || o.callback(queryContinue, leftButton, 0) != keepDragging || o.canAccess(false) {
				t.Fatal("content exposed while dragging")
			}
			if o.callback(tc.event, tc.keys, tc.window) != cancelDrag || o.callback(queryContinue, 0, 3) != cancelDrag || o.canAccess(false) {
				t.Fatal("invalid gesture authorized")
			}
		})
	}
	o := dragging(t)
	o.callback(enterTarget, 0, 2)
	o.callback(leaveTarget, 0, 0)
	if o.callback(queryContinue, 0, 3) != cancelDrag || o.canAccess(false) {
		t.Fatal("accepted release after leave")
	}
}

func TestContentOpenBeforeAccess(t *testing.T) {
	o := dragging(t)
	o.req.ContentOpen = func(dropwire.ContentOpen) bool {
		if o.canAccess(false) {
			t.Fatal("content allowed before enqueue returned")
		}
		return false
	}
	o.callback(enterTarget, 0, 2)
	if o.callback(queryContinue, 0, 3) != cancelDrag || o.canAccess(false) {
		t.Fatal("writer failure authorized content")
	}
}

func TestWrongTargetRevokesDuringAndAfterCommit(t *testing.T) {
	o := dragging(t)
	o.req.ContentOpen = func(dropwire.ContentOpen) bool {
		o.callback(enterTarget, 0, 99)
		return true
	}
	o.callback(enterTarget, 0, 2)
	if o.callback(queryContinue, 0, 3) != cancelDrag || o.canAccess(false) {
		t.Fatal("reentrant target switch was ignored")
	}
	o = dragging(t)
	authorize(t, o)
	if o.callback(enterTarget, 0, 99) != cancelDrag || o.canAccess(false) {
		t.Fatal("late target switch kept content gate open")
	}
}

func TestDropOutcomesNeverReenter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hr, effect uint32
		stream     bool
		state      uint8
	}{
		{"none", dragDrop, 0, false, dropwire.StateRejected},
		{"cancel", dragCancel, 0, false, dropwire.StateCancelled},
		{"unknown", 0x80070490, 0, false, dropwire.StateUnknown},
		{"none-after-stream", dragDrop, 0, true, dropwire.StateUnknown},
		{"cancel-after-stream", dragCancel, 0, true, dropwire.StateUnknown},
		{"unexpected-effect", dragDrop, 2, false, dropwire.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := dragging(t)
			authorize(t, o)
			if tc.stream {
				o.open(0)
			}
			o.returned(tc.hr, tc.effect)
			if o.result.State != tc.state || o.result.HRESULT != tc.hr || o.result.Validate() != nil ||
				o.result.EvidenceFlags&dropwire.EvidenceEnteredOLE == 0 || o.canAccess(true) || o.enter() {
				t.Fatalf("unsafe outcome %+v", o.result)
			}
		})
	}
}

func testDriver(probe *probeTarget) *driver {
	return &driver{bind: func(PrepareRequest) (target, error) { return probe, nil }}
}

func TestDriverReplayAndCancellation(t *testing.T) {
	started, unblock := make(chan struct{}), make(chan struct{})
	agent := testDriver(&probeTarget{run: func(o *operation) {
		o.enter()
		close(started)
		<-unblock // unresponsive native target
		o.returned(dragDrop, 1)
	}})
	defer agent.Close()
	defer close(unblock)
	r := request(t)
	if err := agent.Prepare(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if err := agent.Prepare(t.Context(), r); !errors.Is(err, ErrOperation) {
		t.Fatal("replayed prepare", err)
	}
	r.Offer.Entries[0].Size = 99
	if agent.lookup(1).req.Offer.Entries[0].Size != 6 {
		t.Fatal("retained mutable offer")
	}
	done := make(chan Result, 1)
	go func() { result, _ := agent.Begin(t.Context(), 1); done <- result }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("drag did not start")
	}
	if _, err := agent.Begin(t.Context(), 1); !errors.Is(err, ErrOperation) {
		t.Fatal("replayed Begin", err)
	}
	agent.Cancel(3, dropwire.ReasonCancelledByUser)
	if agent.lookup(1).ctx.Err() != nil {
		t.Fatal("cancelled wrong operation")
	}
	agent.Cancel(1, dropwire.ReasonStaleGrant)
	select {
	case result := <-done:
		if result.State != dropwire.StateUnknown || result.Reason != dropwire.ReasonStaleGrant {
			t.Fatalf("late result %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation waited on native code")
	}
	r = request(t)
	r.Operation = 3
	if err := agent.Prepare(t.Context(), r); err != ErrBusy {
		t.Fatal("reused blocked apartment", err)
	}
}

func TestDriverPolicyAndTargets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate func(*PrepareRequest)
	}{
		{"stale-grant", func(r *PrepareRequest) { r.Current = func() bool { return false } }},
		{"wrong-metadata", func(r *PrepareRequest) { r.Offer.Entries[0].Name = "other.txt" }},
		{"unapproved", func(r *PrepareRequest) { r.ApproveTarget = func(LocalTarget) bool { return false } }},
		{"expired", func(r *PrepareRequest) { r.LeaseDeadline = time.Now() }},
		{"unbound", func(r *PrepareRequest) { r.ContentOpen = nil }},
		{"future-op", func(r *PrepareRequest) { r.Operation = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDriver(&probeTarget{})
			defer d.Close()
			r := request(t)
			tc.invalidate(&r)
			if d.Prepare(t.Context(), r) == nil {
				t.Fatal("invalid prepare accepted")
			}
		})
	}
	o := dragging(t)
	authorize(t, o)
	o.target.(*probeTarget).changed.Store(true)
	if o.canAccess(false) || o.result.Reason != dropwire.ReasonTargetChanged {
		t.Fatal("changed target served")
	}
	o.target.(*probeTarget).changed.Store(false)
	if o.canAccess(false) {
		t.Fatal("revoked target reactivated")
	}
}

func TestDriverProgressAndDelayedRead(t *testing.T) {
	progress := make(chan Result, 2)
	r := request(t)
	r.Progress = func(v Result) { progress <- v }
	agent := testDriver(&probeTarget{run: func(o *operation) {
		o.enter()
		o.callback(enterTarget, 0, 2)
		o.callback(queryContinue, 0, 3)
		o.returned(dragDrop, 1)
		<-o.done
	}})
	defer agent.Close()
	if err := agent.Prepare(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { result, _ := agent.Begin(t.Context(), 1); done <- result }()
	receive := func(ch <-chan Result, want uint8) {
		t.Helper()
		select {
		case v := <-ch:
			if v.State != want || v.Validate() != nil {
				t.Fatalf("unexpected progress %+v", v)
			}
		case <-time.After(time.Second):
			t.Fatal("missing status", want)
		}
	}
	receive(progress, dropwire.StateAccepted)
	o := agent.lookup(1)
	o.open(0)
	receive(progress, dropwire.StateExtracting)
	o.read(0, 0, 6)
	o.release(0)
	receive(done, dropwire.StateCompleted)
}
