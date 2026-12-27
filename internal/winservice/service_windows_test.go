package winservice

import (
	"context"
	"slices"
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

func TestServiceInvalidatesSameSessionAndPowerResume(t *testing.T) {
	r := &fakeRunner{starts: make(chan launch, 1), graceful: true}
	r.id.Store(9)
	requests := make(chan svc.ChangeRequest, 4)
	status := make(chan svc.Status, 5)
	done := make(chan uint32, 1)
	fenced := make(chan uint32, 1)
	fence := func(event uint32) { fenced <- event }
	service := Service{Supervisor: Supervisor{Runner: r}, OnSessionChange: fence, OnPowerEvent: fence}
	go func() { _, code := service.Execute(nil, requests, status); done <- code }()
	receive(t, status)
	if receive(t, status).Accepts&svc.AcceptPowerEvent == 0 {
		t.Fatal("service did not subscribe to power events")
	}
	worker := receive(t, r.starts)
	const resumeAutomatic = 0x12
	for _, req := range []svc.ChangeRequest{
		{Cmd: svc.SessionChange, EventType: windows.WTS_SESSION_UNLOCK},
		{Cmd: svc.PowerEvent, EventType: resumeAutomatic},
	} {
		requests <- req
		if receive(t, fenced) != req.EventType {
			t.Fatal("wrong event delivered")
		}
		next := receive(t, r.starts)
		if next.id != worker.id || worker.w.stops != 1 || worker.w.kills != 0 {
			t.Fatal("previous same-ID worker survived a login or power transition")
		}
		worker = next
	}
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	if receive(t, done) != 0 {
		t.Fatal("unclean shutdown")
	}
}

func TestWorkerConsoleRequiresActiveUnlockedLogin(t *testing.T) {
	for _, info := range []sessionInfoPrefix{
		{Level: 0, SessionID: 1, Flags: 1},
		{Level: 1, SessionID: 2, Flags: 1},
		{Level: 1, SessionID: 1, Flags: 1, State: windows.WTSDisconnected},
		{Level: 1, SessionID: 1, Flags: 0},
		{Level: 1, SessionID: 1, Flags: ^uint32(0)},
	} {
		if info.unlocked(1) {
			t.Fatalf("accepted console state %+v", info)
		}
	}
	ok := sessionInfoPrefix{Level: 1, SessionID: 1, State: windows.WTSActive, Flags: 1}
	if !ok.unlocked(1) {
		t.Fatal("valid unlocked console rejected")
	}
}

// Preparation occurs on the registered SCM callback, with no worker started
// until both durable state and the manager's running identity are verified.
func TestServicePreparesBeforeWorker(t *testing.T) {
	for _, fail := range []string{"prepare", "before-start", "finish"} {
		t.Run(fail, func(t *testing.T) {
			r := &fakeRunner{starts: make(chan launch, 1), graceful: true}
			r.id.Store(1)
			status := make(chan svc.Status, 4)
			req := make(chan svc.ChangeRequest, 1)
			finished := make(chan uint32, 1)
			var events []string
			step := func(name string) error {
				events = append(events, name)
				if name == fail {
					return windows.ERROR_ACCESS_DENIED
				}
				return nil
			}
			service := Service{
				Prepare:    func() error { return step("prepare") },
				Finish:     func() error { return step("finish") },
				Supervisor: Supervisor{Runner: r, BeforeStart: func(context.Context) error { return step("before-start") }},
			}
			go func() { _, code := service.Execute(nil, req, status); finished <- code }()
			if receive(t, status).State != svc.StartPending {
				t.Fatal("did not register with SCM first")
			}
			if fail != "prepare" && receive(t, status).State != svc.Running {
				t.Fatal("missing running status")
			}
			if fail == "finish" {
				receive(t, r.starts)
				req <- svc.ChangeRequest{Cmd: svc.Stop}
			}
			if receive(t, finished) != 1 || len(r.starts) != 0 {
				t.Fatal("reported a clean exit or launched without preparation")
			}
			want := []string{"prepare", "before-start", "finish"}
			if fail == "prepare" {
				want = []string{"prepare", "finish"}
			}
			if !slices.Equal(events, want) {
				t.Fatalf("lifecycle %v, want %v", events, want)
			}
		})
	}
}
