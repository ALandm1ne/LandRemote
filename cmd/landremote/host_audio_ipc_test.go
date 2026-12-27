package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"landremote/internal/manageipc"
)

// The authority serializes all calls, even when a revocation overtakes a
// paused write. The hook can also simulate a lost final flush receipt.
type testPolicyWriter struct {
	record hostAudioPolicyRecord
	writes int
	commit func(hostAudioPolicyRecord) error
}

func (w *testPolicyWriter) read(sid string) (hostAudioPolicyRecord, bool, error) {
	if sid != "console" {
		return hostAudioPolicyRecord{}, true, errHostAudioDenied
	}
	return w.record, w.record.Mode != "off", nil
}

func (w *testPolicyWriter) write(sid, expected string, next hostAudioPolicyRecord) error {
	if sid != "console" || expected != w.record.Generation || next.AllowLANPCM {
		return manageipc.ErrConflict
	}
	w.writes++
	if w.commit != nil {
		if err := w.commit(next); err != nil {
			return err
		}
	}
	w.record = next
	return nil
}

func audioFixture(t *testing.T) (context.Context, *hostAudioAuthority, *testPolicyWriter, hostAudioRequest) {
	t.Helper()
	w := &testPolicyWriter{record: hostAudioPolicyRecord{Version: 1, Generation: "0", Mode: "off"}}
	a := newAudioAuthority(t.Context(), "console", manageipc.NewID(), w, func() bool { return true }, nil)
	a.admit = func() (func(), error) { return func() {}, nil }
	if a.view().CanElevate || a.view().Capable || a.acknowledge(a.snapshot(), "off") != nil || !a.view().CanElevate {
		t.Fatal("worker capability handshake")
	}
	q := hostAudioRequest{Version: 1, Op: audioApplyOp, RequestID: manageipc.NewID(), ExpectedGeneration: "0", Intent: "endpoint", WorkerInstance: a.view().WorkerInstance}
	return context.WithValue(t.Context(), audioAuthorityKey{}, a), a, w, q
}

func testAudioStop() hostAudioRequest {
	return hostAudioRequest{Version: 1, Op: audioStopOp, RequestID: manageipc.NewID(), ExpectedGeneration: "0", Intent: "off"}
}

func TestAudioEmergencyIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, a, disk, q := audioFixture(t)
		started, unblock := make(chan struct{}), make(chan struct{})
		disk.commit = func(r hostAudioPolicyRecord) error {
			if r.Mode == "endpoint" {
				close(started)
				<-unblock
			}
			return nil
		}
		result := make(chan error, 1)
		go func() { _, err := applyHostAudioPolicy(ctx, q); result <- err }()
		<-started
		old := a.snapshot()
		stop := testAudioStop()
		// The 150 ms response budget does not include a wait for disk.
		s, err := applyHostAudioPolicy(ctx, stop)
		if !errors.Is(err, manageipc.ErrPending) || s.State != "closing" || s.Saved || s.CanElevate {
			t.Fatal("stop queued behind enable", s, err)
		}
		select {
		case <-a.wake:
		default:
			t.Fatal("no independent worker wake")
		}
		frame := a.snapshot()
		if frame.Mode != "off" || frame.Revision <= old.Revision || a.acknowledge(old, "off") != nil || a.view().Revoked {
			t.Fatal("obsolete worker ACK completed revocation")
		}
		if a.acknowledge(frame, "closing") != nil || a.view().Revoked || a.acknowledge(frame, "off") != nil {
			t.Fatal("shutdown receipts")
		}
		// A mutex waiter is not a durable suspension in a synctest bubble.
		if a.writes.TryLock() || disk.writes != 1 || a.view().Saved {
			t.Fatal("not serialized with in-flight writer")
		}
		close(unblock)
		if err := <-result; !errors.Is(err, manageipc.ErrConflict) {
			t.Fatal("late enable returned success", err)
		}
		a.join.Wait()
		s, err = applyHostAudioPolicy(ctx, stop)
		if err != nil || !s.Revoked || !s.Saved || !s.Applied || s.State != "off" || s.Generation != "2" ||
			disk.writes != 2 || disk.record.Mode != "off" || a.snapshot().Mode != "off" {
			t.Fatal("unconfirmed shutdown", s, disk.record, err)
		}
		if _, err := applyHostAudioPolicy(ctx, q); !errors.Is(err, manageipc.ErrConflict) || disk.writes != 2 {
			t.Fatal("duplicate old request restored an allow")
		}
	})
}

func TestHostAudioWorkerRevocation(t *testing.T) {
	for _, nativeFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, a, disk, q := audioFixture(t)
			p := newTestHostAudioPolicy()
			id, _ := p.console()
			r := newHostAudioRuntime(id, func() bool { return true })
			defer r.close()
			p.runtime, p.readPolicy = r, r.ceiling
			observe := func(want string) {
				t.Helper()
				frame := a.snapshot()
				state, err := r.receive(frame)
				if err != nil || state != want || a.acknowledge(frame, state) != nil {
					t.Fatalf("got %q, want %q, err %v", state, want, err)
				}
			}
			if s, err := applyHostAudioPolicy(ctx, q); err != nil || s.Applied || !s.Saved || s.Active != "none" {
				t.Fatal("reported active before worker ACK", s, err)
			}
			observe("ready")
			ceiling, err := p.Snapshot()
			if err != nil || !ceiling.supported() {
				t.Fatal(err)
			}
			g, err := p.Acquire(ctx, ceiling, 1)
			if err != nil || g.PCMAllowed || !g.lease.gate.attach() || p.AuthorizeStart(g) != nil {
				t.Fatal("bad grant", err)
			}
			observe("ready")
			if p.ValidateAfterStart(g) != nil {
				t.Fatal("start")
			}
			observe("active")
			leave, ok := g.lease.gate.TryEnter(commitWriteRTP, g.GrantGeneration)
			if !ok {
				t.Fatal("write")
			}
			if _, err := applyHostAudioPolicy(ctx, testAudioStop()); !errors.Is(err, manageipc.ErrPending) {
				t.Fatal("closed before drain", err)
			}
			observe("closing")
			if _, ok := g.lease.gate.TryEnter(commitWriteRTP, g.GrantGeneration); ok || p.CheckActive(g) == nil {
				t.Fatal("new commit during revoke")
			}
			first, last := leave, g.lease.gate.nativeClosed
			if nativeFirst {
				first, last = last, first
			}
			first()
			synctest.Wait()
			observe("closing")
			if disk.record.Mode != "endpoint" || a.view().Saved || a.view().Revoked {
				t.Fatal("premature dirty clearance")
			}
			last()
			<-g.lease.done
			observe("off")
			a.join.Wait()
			if s := a.view(); !s.Saved || !s.Revoked || s.State != "off" || disk.record.Mode != "off" {
				t.Fatal("missing final receipt", s)
			}
		})
	}
}

func TestHostAudioPersistenceFailure(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, a, disk, q := audioFixture(t)
			if _, err := applyHostAudioPolicy(ctx, q); err != nil || a.acknowledge(a.snapshot(), "ready") != nil {
				t.Fatal(err)
			}
			disk.commit = func(r hostAudioPolicyRecord) error {
				if advanced {
					disk.record.Generation = r.Generation
				}
				return errHostAudioDenied
			}
			stop := func() hostAudioStatus {
				t.Helper()
				_, _ = applyHostAudioPolicy(ctx, testAudioStop())
				if a.acknowledge(a.snapshot(), "off") != nil {
					t.Fatal("stop ACK")
				}
				a.join.Wait()
				return a.view()
			}
			s := stop()
			if s.Saved || s.CanElevate || !s.Revoked || s.Reason != audioSaveUnconfirmed || s.Generation != disk.record.Generation || a.snapshot().Mode != "off" {
				t.Fatal("lost failure or CAS cursor", s)
			}
			q.ExpectedGeneration, q.RequestID = s.Generation, manageipc.NewID()
			if _, err := applyHostAudioPolicy(ctx, q); err == nil {
				t.Fatal("late approval after failed save")
			}
			restarted := newAudioAuthority(ctx, "console", manageipc.NewID(), disk, func() bool { return true }, nil)
			if restarted.snapshot().Mode != "off" || restarted.view().Saved {
				t.Fatal("resurrected dirty grant")
			}
			disk.commit = nil
			if s = stop(); !s.Saved || !s.CanElevate || s.State != "off" {
				t.Fatal("stop retry", s)
			}
		})
	}
}

func TestHostAudioCASAndConsent(t *testing.T) {
	ctx, a, disk, q := audioFixture(t)
	if _, err := applyHostAudioPolicy(t.Context(), q); !errors.Is(err, manageipc.ErrAccessDenied) {
		t.Fatal("no verified authority")
	}
	for _, edit := range []func(*hostAudioRequest){
		func(q *hostAudioRequest) { q.WorkerInstance = manageipc.NewID() },
		func(q *hostAudioRequest) { q.ExpectedGeneration = "2" },
		func(q *hostAudioRequest) { q.Consent = 1 },
		func(q *hostAudioRequest) { q.Intent = "process" },
		func(q *hostAudioRequest) { q.Intent, q.Consent = "process", 1 },
	} {
		bad := q
		edit(&bad)
		if _, err := applyHostAudioPolicy(ctx, bad); err == nil || disk.writes != 0 || a.snapshot().Mode != "off" {
			t.Fatal("invalid expansion", bad)
		}
	}
	if _, err := applyHostAudioPolicy(ctx, q); err != nil || a.acknowledge(a.snapshot(), "ready") != nil {
		t.Fatal(err)
	}
	if s, err := applyHostAudioPolicy(ctx, q); err != nil || s.Generation != "1" || disk.writes != 1 {
		t.Fatal("replay", s, err)
	}
	q.ExpectedGeneration = "1"
	if _, err := applyHostAudioPolicy(ctx, q); !errors.Is(err, manageipc.ErrOperationMismatch) || disk.writes != 1 {
		t.Fatal("requestID mismatch", err)
	}
	if err := a.acknowledge(a.snapshot(), "off"); err == nil {
		t.Fatal("inconsistent worker ACK")
	}
	s := a.view()
	got, err := readAudioProjection(audioProjection(s, nil))
	if err != nil || got != s {
		t.Fatal("projection", s, got, err)
	}
	a.detach()
	if a.snapshot().Mode != "off" || a.view().Capable {
		t.Fatal("disconnected worker")
	}
	disk.record = hostAudioPolicyRecord{Version: 1, Generation: "9", Mode: "process", CrossDeviceConsentVersion: 1}
	b := newAudioAuthority(ctx, "console", manageipc.NewID(), disk, func() bool { return true }, nil)
	if b.acknowledge(b.snapshot(), "off") != nil || b.view().Configured != "process" || b.view().ProcessAvailable || b.snapshot().Mode != "off" || b.view().Reason == "" {
		t.Fatal("unsupported Process silently fell back", b.view())
	}
}

func TestHostAudioControlEnvelope(t *testing.T) {
	ctx, a, _, q := audioFixture(t)
	data, _ := json.Marshal(q)
	line := string(data)
	for _, bad := range []string{
		line + line, line + " null", "null", strings.Repeat(" ", 1025) + line,
		strings.Replace(line, `"intent"`, `"\u0069ntent":"process","intent"`, 1),
		strings.Replace(line, `"v":1`, `"v":1,"sid":"console"`, 1),
		strings.Replace(line, `"expectedGeneration":"0"`, `"expectedGeneration":"01"`, 1),
		strings.Replace(line, `"crossDeviceConsentVersion":0`, `"crossDeviceConsentVersion":null`, 1),
		strings.Replace(line, `"crossDeviceConsentVersion":0`, `"crossDeviceConsentVersion":false`, 1),
		strings.Replace(line, "endpoint", string([]byte{255}), 1),
	} {
		if _, err := decodeHostAudioRequest([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	query := audioQuery()
	data, _ = json.Marshal(query)
	var out bytes.Buffer
	var reply audioControlReply
	if hostAudioControl(ctx, bytes.NewReader(data), &out, applyHostAudioPolicy) != nil || json.Unmarshal(out.Bytes(), &reply) != nil ||
		!reply.OK || reply.RequestID != query.RequestID || reply.Audio != a.view() || bytes.Count(out.Bytes(), []byte{'\n'}) != 1 {
		t.Fatal(out.String())
	}
}

func TestHostAudioSnapshotFence(t *testing.T) {
	r := newHostAudioRuntime(hostConsoleIdentity{}, func() bool { return true })
	defer r.close()
	if _, err := r.receive(manageipc.AudioSnapshot{Revision: 1, Generation: new(uint64(8)), Mode: "off"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []manageipc.AudioSnapshot{
		{Revision: 2, Generation: new(uint64(7)), Mode: "endpoint"},
		{Revision: 2, Generation: new(uint64(8)), Mode: "endpoint"},
		{Revision: 2, Generation: new(uint64(9)), Mode: "process"},
		{Revision: 1, Generation: new(uint64(9)), Mode: "endpoint"},
	} {
		if _, err := r.receive(s); err == nil || r.ceiling().Enabled {
			t.Fatal("unverified frame", s)
		}
	}
	r.close()
	if _, err := r.receive(manageipc.AudioSnapshot{Revision: 3, Generation: new(uint64(9)), Mode: "endpoint"}); err == nil {
		t.Fatal("reopened retired owner")
	}
}

func TestHostAudioLegacyWorkerAndUnconfirmedReceipts(t *testing.T) {
	disk := &testPolicyWriter{record: hostAudioPolicyRecord{Version: 1, Generation: "1", Mode: "endpoint"}}
	a := newAudioAuthority(t.Context(), "console", manageipc.NewID(), disk, func() bool { return true }, nil)
	ctx := context.WithValue(t.Context(), audioAuthorityKey{}, a)
	for _, q := range []hostAudioRequest{audioQuery(), testAudioStop()} {
		s, err := applyHostAudioPolicy(ctx, q)
		if s.Capable || s.CanElevate || s.Revoked || s.State != "unconfirmed" || s.Reason == "" ||
			(err == nil) != (q.Op == audioStatusOp) || disk.writes != 0 || a.closing != nil || a.snapshot().Mode != "off" {
			t.Fatal("legacy worker claimed shutdown", s, err)
		}
	}
	_, ready, _, _ := audioFixture(t)
	for _, edit := range []func(*hostAudioStatus){
		func(s *hostAudioStatus) { s.Saved = false },
		func(s *hostAudioStatus) { s.Applied = false },
		func(s *hostAudioStatus) { s.Revoked = false },
		func(s *hostAudioStatus) { s.Capable = false },
		func(s *hostAudioStatus) { s.Active = "endpoint" },
		func(s *hostAudioStatus) { s.Configured = "process" },
		func(s *hostAudioStatus) { s.State = "active" },
		func(s *hostAudioStatus) { s.State = "unknown" },
	} {
		s := ready.view()
		edit(&s)
		if _, err := readAudioProjection(audioProjection(s, nil)); err == nil {
			t.Fatal("accepted contradictory receipt", s)
		}
	}
}

func TestHostAudioDeniedBySession(t *testing.T) {
	cfg := PairedVideoHostConfig{AudioPolicy: newTestHostAudioPolicy(), DisableAudio: true}
	if new(sessionAudio).narrow(&cfg, true) {
		t.Fatal("--no-audio overridden by host policy")
	}
	ctx, a, disk, q := audioFixture(t)
	allowed := true
	a.allowed = func() bool { return allowed }
	disk.commit = func(hostAudioPolicyRecord) error {
		allowed = false // a console transition before publication
		return nil
	}
	if s, err := applyHostAudioPolicy(ctx, q); err == nil || s.CanElevate || a.snapshot().Mode != "off" || !a.failed {
		t.Fatal("login changed during a grant", s, err)
	}
}
