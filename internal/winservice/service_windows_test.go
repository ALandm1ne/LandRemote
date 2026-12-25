package winservice

import (
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func TestServiceControls(t *testing.T) {
	for _, stop := range []svc.Cmd{svc.Stop, svc.Shutdown, svc.PreShutdown} {
		r := &fakeRunner{starts: make(chan launch, 1), graceful: true}
		r.id.Store(1)
		requests := make(chan svc.ChangeRequest, 4)
		status := make(chan svc.Status, 5)
		done := make(chan uint32, 1)
		service := Service{Supervisor: Supervisor{Runner: r}}
		go func() { _, code := service.Execute(nil, requests, status); done <- code }()
		if receive(t, status).State != svc.StartPending || receive(t, status).State != svc.Running {
			t.Fatal("service startup")
		}
		first := receive(t, r.starts)
		r.id.Store(2)
		requests <- svc.ChangeRequest{Cmd: svc.SessionChange, EventType: windows.WTS_SESSION_UNLOCK}
		requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
		if receive(t, status).State != svc.Running || len(r.starts) != 0 {
			t.Fatal("unrelated session event replaced worker")
		}
		requests <- svc.ChangeRequest{Cmd: svc.SessionChange, EventType: windows.WTS_CONSOLE_CONNECT}
		next := receive(t, r.starts)
		if next.id != 2 || first.w.stops != 1 {
			t.Fatal("console replacement")
		}
		requests <- svc.ChangeRequest{Cmd: stop}
		pending := receive(t, status)
		wantWait := DefaultRestartPolicy().StopTimeout + terminationWait
		if pending.State != svc.StopPending || pending.WaitHint != uint32(wantWait.Milliseconds()) || pending.CheckPoint == 0 {
			t.Fatalf("unexpected pending status: %+v", pending)
		}
		if receive(t, done) != 0 || next.w.stops != 1 || len(r.starts) != 0 {
			t.Fatal("service shutdown", stop)
		}
	}
}
