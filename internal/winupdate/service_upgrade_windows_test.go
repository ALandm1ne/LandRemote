package winupdate

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
)

func TestServiceUpgradeRejectsUnauthorizedPreparation(t *testing.T) {
	e, _ := signedServiceFixture(t)
	if !errors.Is(ServiceUpgradeReady(serviceCurrent, serviceTarget), ErrServiceUnsupported) {
		t.Fatal("development build accepted")
	}
	if !errors.Is(ServiceUpgradeReady(serviceCurrent, serviceCurrent), managedstate.ErrFloor) {
		t.Fatal("version floor bypass")
	}
	deny := errors.New("revoked control or pending display restoration")
	installer := bytes.NewReader([]byte("package"))
	if _, err := PrepareServiceUpgrade(t.Context(), serviceCurrent, serviceTarget, e, installer, nil); err == nil {
		t.Fatal("nil authorization")
	}
	if _, err := PrepareServiceUpgrade(t.Context(), serviceCurrent, serviceTarget, e, installer, func() error { return deny }); !errors.Is(err, deny) {
		t.Fatal(err)
	}
	if installer.Len() != len("package") {
		t.Fatal("read material despite denied authorization")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PrepareServiceUpgrade(ctx, serviceCurrent, serviceTarget, e, installer, func() error { t.Fatal("authorized after cancel"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	tx := new(ServiceUpgrade)
	if tx.Abort() != nil || tx.Abort() != nil || tx.Commit(t.Context()) == nil {
		t.Fatal("abort did not seal transaction")
	}
	for _, role := range []string{"service-apply", "service-recover"} {
		if RunHelper([]string{role, randomHex(16), randomHex(16)}) == nil || RunHelper([]string{role, "--installer", filepath.Join(t.TempDir(), "arbitrary.exe")}) == nil {
			t.Fatal("untrusted helper invocation")
		}
	}
}

func TestServiceStageSecurityAndLimits(t *testing.T) {
	for _, sddl := range []string{serviceDirSDDL, serviceFileSDDL} {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil || sd.String() != sddl || strings.Contains(sddl, "BA") {
			t.Fatal("stage ACL must be SYSTEM only", err)
		}
	}
	t.Setenv("HTTPS_PROXY", "sensitive")
	t.Setenv("LANDREMOTE_UPDATE_STATE_DIR", "untrusted")
	env, err := serviceEnvironment(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 5 || strings.Contains(strings.Join(env, ";"), "sensitive") || strings.Contains(strings.Join(env, ";"), "untrusted") {
		t.Fatal("untrusted environment inherited")
	}
	data := []byte("sample")
	path := filepath.Join(t.TempDir(), "sample.exe")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := stageOpenSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = serviceIdentity(windows.Handle(f.Fd())); err != nil {
		t.Fatal(err)
	}
	if systemObject(windows.Handle(f.Fd()), false) {
		t.Fatal("accepted ordinary temporary file as a staged payload")
	}
	size := int64(len(data))
	if err = checkFileDigest(t.Context(), f, size, serviceDigest(data)); err != nil {
		t.Fatal(err)
	}
	if checkFileDigest(t.Context(), f, size, serviceDigest(nil)) == nil || checkFileDigest(t.Context(), f, size+1, serviceDigest(data)) == nil || checkServicePE(f, serviceTarget) == nil {
		t.Fatal("accepted mismatched digest, size, or invalid PE")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(checkFileDigest(ctx, f, size, serviceDigest(data)), context.Canceled) {
		t.Fatal("digest ignored cancellation")
	}
}

func nextRecord(l serviceLedger, phase string) serviceLedger {
	l.Revision++
	l.Phase, l.Previous = phase, l.Digest
	l.Digest = l.checksum()
	return l
}

func ledgerFixture() serviceLedger {
	l := serviceLedger{Installation: randomHex(16), Operation: randomHex(16), Running: serviceCurrent, Target: serviceTarget,
		Candidate: randomHex(32), BeforeSHA: randomHex(32), AfterSHA: randomHex(32), InstallerSHA: randomHex(32), Executor: 1, ProcessStart: time.Now().UnixNano(), Job: 1,
		Receipt: randomHex(32), Before: serviceSnapshot{Installed: true, State: "running", StartType: "manual"}}
	return nextRecord(l, "reserved")
}

func TestServiceCommitAtMostOnceAndRecovery(t *testing.T) {
	l := ledgerFixture()
	if !l.follows(serviceLedger{}) || !nextRecord(l, "aborted").follows(l) || nextRecord(l, "committed").follows(l) {
		t.Fatal("reservation gate")
	}
	for _, phase := range []string{"drained", "committed", "fencing", "stopping", "installing"} {
		next := nextRecord(l, phase)
		if !next.follows(l) || next.follows(next) {
			t.Fatal("invalid or replayable handoff", phase)
		}
		for _, change := range []func(*serviceLedger){
			func(l *serviceLedger) { l.Executor++ },
			func(l *serviceLedger) { l.Previous = randomHex(32) },
			func(l *serviceLedger) { l.Operation = randomHex(16) },
			func(l *serviceLedger) { l.Candidate = randomHex(32) },
			func(l *serviceLedger) { l.Target = "9.9.9" },
			func(l *serviceLedger) { l.Revision++ },
		} {
			bad := next
			change(&bad)
			bad.Digest = bad.checksum()
			if bad.follows(l) {
				t.Fatal("accepted changed transaction", phase)
			}
		}
		l = next
	}
	started := nextRecord(l, "setup_started")
	if started.follows(l) {
		t.Fatal("launch without a process identity")
	}
	started.SetupPID, started.SetupStart = 8, time.Now().UnixNano()
	started.Digest = started.checksum()
	if !started.follows(l) {
		t.Fatal("missing Setup process identity")
	}
	l = started
	for _, exit := range []uint32{0, 1, 3010} {
		done := nextRecord(l, "recovering")
		done.SetupExit = &exit
		done.Digest = done.checksum()
		if !done.follows(l) {
			t.Fatal("missing recovery transition")
		}
		if nextRecord(done, "ready").follows(done) != (exit == 0) || nextRecord(done, "reboot_required").follows(done) != (exit == 3010) {
			t.Fatal("incorrect outcome classification", exit)
		}
		for _, state := range []string{"installing", "committed", "reserved"} {
			if nextRecord(done, state).follows(done) {
				t.Fatal("recovery granted another execution")
			}
		}
	}
}

func TestServiceUpgradeRequiresExactlyOneBoundSubject(t *testing.T) {
	desktop, op, subject := randomHex(32), randomHex(16), randomHex(32)
	for _, tc := range []struct {
		desktop, op, subject string
		valid                bool
	}{
		{desktop, "", "", true},
		{"", op, subject, true},
		{desktop, op, subject, false},
		{"", "", "", false},
		{"", op, "", false},
		{"", "", subject, false},
		{"", strings.Repeat("0", 32), subject, false},
		{"", op, strings.Repeat("0", 64), false},
		{"", op, "unknown", false},
	} {
		l := ledgerFixture()
		l.Receipt, l.RemoteOperation, l.RemoteSubject = tc.desktop, tc.op, tc.subject
		l.Digest = l.checksum()
		if l.follows(serviceLedger{}) != tc.valid {
			t.Fatal("ledger subject validation")
		}
	}
	deny := func() error { t.Fatal("malformed remote subject reached authorization"); return nil }
	if _, err := PrepareRemoteServiceUpgrade(t.Context(), serviceCurrent, serviceTarget, ServiceEvidence{}, bytes.NewReader(nil), deny, op, ""); err == nil {
		t.Fatal("accepted missing remote subject")
	}
	if _, err := PrepareServiceUpgrade(t.Context(), serviceCurrent, serviceTarget, ServiceEvidence{}, bytes.NewReader(nil), func() error { return nil }, ""); err == nil {
		t.Fatal("accepted missing desktop watcher")
	}
	if ServiceResumeAllowed(randomHex(16), op, subject, serviceTarget, randomHex(16)) {
		t.Fatal("ordinary test process authorized as an active worker")
	}
}

func TestServiceRemoteResumeBoundToCommitAndOneSession(t *testing.T) {
	l := ledgerFixture()
	l.Receipt, l.RemoteOperation, l.RemoteSubject = "", randomHex(16), randomHex(32)
	l.Digest = l.checksum()
	chain := []serviceLedger{l}
	zero := uint32(0)
	for _, phase := range []string{"drained", "committed", "fencing", "stopping", "installing", "setup_started", "recovering", "ready"} {
		n := nextRecord(l, phase)
		switch phase {
		case "setup_started":
			n.SetupPID, n.SetupStart = 17, time.Now().UnixNano()
		case "recovering":
			n.SetupExit = &zero
		}
		n.Digest = n.checksum()
		if !n.follows(l) {
			t.Fatal("invalid fixture", phase)
		}
		for _, change := range []func(*serviceLedger){
			func(r *serviceLedger) { r.RemoteOperation = randomHex(16) },
			func(r *serviceLedger) { r.RemoteSubject = randomHex(32) },
			func(r *serviceLedger) { r.RemoteOperation, r.RemoteSubject, r.Receipt = "", "", randomHex(32) },
		} {
			bad := n
			change(&bad)
			bad.Digest = bad.checksum()
			if bad.follows(l) {
				t.Fatal("changed immutable subject", phase)
			}
		}
		chain, l = append(chain, n), n
	}
	if err := publishServiceResult(0, l); err != nil {
		t.Fatal("private remote result attempted public registry write")
	}
	receipt := serviceResume{Commit: chain[2].Digest, StartedMS: 100}
	receipt.Digest = receipt.checksum()
	sid := randomHex(16)
	claim := func(r serviceResume, chain []serviceLedger, sid string, now int64) (serviceResume, bool) {
		return r.claim(chain, l.Installation, l.RemoteOperation, l.RemoteSubject, l.Target, sid, now)
	}
	for i := range chain {
		if _, ok := claim(receipt, chain[:i], sid, 200); ok {
			t.Fatal("pending operation accepted")
		}
	}
	for _, phase := range []string{"aborted", "repair_required", "reboot_required", "failed", "unknown"} {
		bad := append([]serviceLedger(nil), chain...)
		bad[len(bad)-1].Phase = phase
		if _, ok := claim(receipt, bad, sid, 200); ok {
			t.Fatal("unverified completion accepted", phase)
		}
	}
	for _, tc := range []struct{ install, op, subject, running, session string }{
		{randomHex(16), l.RemoteOperation, l.RemoteSubject, l.Target, sid},
		{l.Installation, randomHex(16), l.RemoteSubject, l.Target, sid},
		{l.Installation, l.RemoteOperation, randomHex(32), l.Target, sid},
		{l.Installation, l.RemoteOperation, l.RemoteSubject, l.Running, sid},
		{l.Installation, l.RemoteOperation, l.RemoteSubject, l.Target, strings.Repeat("0", 32)},
	} {
		if _, ok := receipt.claim(chain, tc.install, tc.op, tc.subject, tc.running, tc.session, 200); ok {
			t.Fatal("unrelated remote update resume")
		}
	}
	first, ok := claim(receipt, chain, sid, 200)
	if !ok || first.Replacement == "" || first.Replacement == sid || first.StartedMS != receipt.StartedMS {
		t.Fatal("first replacement not bound")
	}
	end := first.StartedMS + resumeLimit.Milliseconds()
	if retry, ok := claim(first, chain, sid, end-1); !ok || retry != first {
		t.Fatal("same-session retry failed or renewed the receipt")
	}
	if _, ok := claim(first, chain, randomHex(16), 300); ok {
		t.Fatal("second replacement SID accepted")
	}
	for _, now := range []int64{first.StartedMS - 1, end, end + 1} {
		if _, ok := claim(first, chain, sid, now); ok {
			t.Fatal("resume outside fixed budget")
		}
	}
	for _, bad := range []serviceResume{{}, {Commit: first.Commit, Digest: first.Digest, StartedMS: first.StartedMS}, {Commit: chain[1].Digest, StartedMS: first.StartedMS}} {
		if bad.Digest == "" {
			bad.Digest = bad.checksum()
		}
		if _, ok := claim(bad, chain, sid, 200); ok {
			t.Fatal("missing, damaged or unrelated receipt accepted")
		}
	}
}

func TestServiceRecoveryTaskBinding(t *testing.T) {
	l := ledgerFixture()
	dir := filepath.Join(t.TempDir(), "A & B")
	raw := taskDocument(dir, l)
	if !validTaskDocument(raw, dir, l) {
		t.Fatal("recovery action did not round-trip")
	}
	other := l
	other.Operation = randomHex(16)
	if validTaskDocument(raw, dir, other) || validTaskDocument(raw, filepath.Dir(dir), l) || validTaskDocument(raw[:len(raw)-1], dir, l) {
		t.Fatal("accepted unrelated or malformed recovery task")
	}
}

func TestServiceWatcherObservesOnlyOnce(t *testing.T) {
	for _, decision := range []string{"abort", "observe", "uncertain"} {
		parent, child := net.Pipe()
		w := ServiceWatch{conn: parent}
		done := make(chan error, 1)
		go func() {
			defer child.Close()
			m, err := receive(child)
			if err != nil || m.Kind != decision || m.ProtocolVersion != ProtocolVersionV2 || m.Request != nil || len(m.WatchPIDs) > 0 {
				done <- errors.New("unexpected observation command")
				return
			}
			response := "aborted"
			if decision != "abort" {
				response = "observing"
			}
			done <- send(child, message{Kind: response, ProtocolVersion: ProtocolVersionV2})
		}()
		act := w.Abort
		if decision == "observe" {
			act = w.Commit
		} else if decision == "uncertain" {
			act = w.ObserveUnknown
		}
		if err := act(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil || w.Abort() != nil || w.Commit() == nil || w.ObserveUnknown() == nil {
			t.Fatal("observer decision was replayable", err)
		}
	}
	if _, err := BeginServiceWatch(t.Context(), TransactionRequest{}); err == nil {
		t.Fatal("non-B2 watcher accepted")
	}
}

func TestServiceResultRejectsReplayAndPrematureSuccess(t *testing.T) {
	id, op, sums, sig := randomHex(16), randomHex(16), randomHex(32), randomHex(32)
	receipt := serviceReceipt(id, op, serviceTarget, sums, sig)
	for _, other := range []string{
		serviceReceipt(randomHex(16), op, serviceTarget, sums, sig),
		serviceReceipt(id, randomHex(16), serviceTarget, sums, sig),
		serviceReceipt(id, op, serviceCurrent, sums, sig),
		serviceReceipt(id, op, serviceTarget, randomHex(32), sig),
		serviceReceipt(id, op, serviceTarget, sums, randomHex(32)),
	} {
		if receipt == other {
			t.Fatal("result was not bound to this desktop and release")
		}
	}
	zero, reboot := uint32(0), uint32(3010)
	p := serviceResult{Schema: 1, Receipt: receipt, Phase: "ready", Exit: &zero, QtSHA256: randomHex(32), QtSize: 1}
	if !p.valid() || p.installResult().Outcome == "installed" {
		t.Fatal("service status bypassed worker and image verification")
	}
	for _, change := range []func(*serviceResult){
		func(q *serviceResult) { q.Schema++ },
		func(q *serviceResult) { q.Receipt = "" },
		func(q *serviceResult) { q.Phase = "committed" },
		func(q *serviceResult) { q.Exit = &reboot },
		func(q *serviceResult) { q.Exit = nil },
		func(q *serviceResult) { q.QtSHA256 = "" },
		func(q *serviceResult) { q.QtSize = 0 },
	} {
		q := p
		change(&q)
		if q.valid() || q.installResult().Outcome != "unknown" {
			t.Fatal("invalid outcome accepted")
		}
	}
	p = serviceResult{Schema: 1, Receipt: receipt, Phase: "reboot_required", Exit: &reboot}
	if r := p.installResult(); !p.valid() || !r.RebootRequired || r.Outcome != "recovery_failed" || r.ServiceRestored || r.WorkerReady {
		t.Fatal("3010 must require recovery before relaunch")
	}
}

func TestServiceHealthRequiresBoundManager(t *testing.T) {
	l := ledgerFixture()
	zero := uint32(0)
	l.Phase, l.SetupExit = "recovering", &zero
	l.Digest = l.checksum()
	h := serviceHealth{l.Digest, l.Target, 77, 55}
	if !h.matches(l, 77, 55) || h.matches(l, 78, 55) || h.matches(l, 77, 56) {
		t.Fatal("health proof failed to bind the manager process")
	}
	for _, change := range []func(*serviceLedger){
		func(l *serviceLedger) { l.Phase = "installing" },
		func(l *serviceLedger) { l.SetupExit = nil },
		func(l *serviceLedger) { l.Digest = randomHex(32) },
		func(l *serviceLedger) { l.Target = serviceCurrent },
	} {
		bad := l
		change(&bad)
		if h.matches(bad, 77, 55) {
			t.Fatal("accepted a stale manager health report")
		}
	}
	if ReportServiceHealth(serviceTarget) == nil {
		t.Fatal("unprivileged process published manager health")
	}
}
