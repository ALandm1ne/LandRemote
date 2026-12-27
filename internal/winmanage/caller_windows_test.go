package winmanage

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"landremote/internal/manageipc"
)

func sampleLease() (consoleLease, Caller) {
	l := consoleLease{ConsoleUser: ConsoleUser{UserSID: "S-1-5-21-1-2-3-1001", LogonSID: "S-1-5-5-42-123", AuthID: 123, SessionID: 5}, epoch: 9}
	c := Caller{UserSID: l.UserSID, LogonSID: l.LogonSID, AuthID: l.AuthID, SessionID: l.SessionID, ConsoleEpoch: l.epoch,
		PID: 55, ParentPID: 4, ProcessCreated: 33, IntegrityRID: mediumRID, Interactive: true, ProcessClass: ConsoleProcess}
	return l, c
}

func TestCallerBinding(t *testing.T) {
	l, c := sampleLease()
	if !c.allowed(manageipc.Control, false, l) || !c.allowed(manageipc.Emergency, false, l) {
		t.Fatal("interactive login denied")
	}
	for _, ch := range []manageipc.Channel{manageipc.Admin, manageipc.Worker, manageipc.View, manageipc.Maint} {
		if c.allowed(ch, false, l) {
			t.Fatal(ch, "accepted ordinary login")
		}
	}
	for name, change := range map[string]func(*Caller){
		"restricted":  func(x *Caller) { x.Restricted = true },
		"app":         func(x *Caller) { x.AppContainer = true },
		"network":     func(x *Caller) { x.Network = true },
		"anonymous":   func(x *Caller) { x.Anonymous = true },
		"uiaccess":    func(x *Caller) { x.UIAccess = true },
		"interactive": func(x *Caller) { x.Interactive = false },
		"lower":       func(x *Caller) { x.IntegrityRID-- },
		"session":     func(x *Caller) { x.SessionID++ },
		"luid":        func(x *Caller) { x.AuthID++ },
		"user":        func(x *Caller) { x.UserSID += "0" },
		"logon":       func(x *Caller) { x.LogonSID += "0" },
		"epoch":       func(x *Caller) { x.ConsoleEpoch++ },
		"creation":    func(x *Caller) { x.ProcessCreated = 0 },
		"role":        func(x *Caller) { x.ProcessClass = WorkerProcess },
	} {
		bad := c
		change(&bad)
		if bad.allowed(manageipc.Control, false, l) {
			t.Fatal("missing check", name)
		}
	}
	admin := c
	admin.ProcessClass = ApprovalProcess
	admin.UserSID = "S-1-5-21-1-2-3-500"
	admin.AuthID++
	admin.LogonSID += "5"
	admin.Elevated = true
	admin.AdminEnabled = true
	admin.IntegrityRID = highRID
	if !admin.allowed(manageipc.Admin, false, l) || admin.allowed(manageipc.Control, false, l) {
		t.Fatal("elevated caller role")
	}
	admin.AdminEnabled = false
	if admin.allowed(manageipc.Admin, false, l) {
		t.Fatal("filtered admin")
	}

	sys := Caller{UserSID: systemSID, AuthID: 999, ProcessCreated: 123, PID: 333, ProcessClass: ServiceProcess, IntegrityRID: systemRID, ConsoleEpoch: l.epoch}
	if !sys.allowed(manageipc.Control, true, l) || sys.allowed(manageipc.View, true, l) {
		t.Fatal("Session 0 service role")
	}
	sys.SessionID = l.SessionID
	if sys.allowed(manageipc.Control, true, l) {
		t.Fatal("nonzero service session")
	}
	sys.ProcessClass = WorkerProcess
	if !sys.allowed(manageipc.Worker, false, l) || !sys.allowed(manageipc.View, true, l) {
		t.Fatal("Worker role")
	}
	sys.SessionID++
	if sys.allowed(manageipc.Worker, false, l) {
		t.Fatal("foreign Worker")
	}

	e := Endpoint{manageipc.View, manageipc.NewID(), manageipc.NewID()}
	w := manageipc.NewID()
	b := Binding{InstallationID: e.InstallationID, PID: c.PID, ParentPID: c.ParentPID, ProcessCreated: c.ProcessCreated, Class: ViewerProcess}
	route, token, err := NewRoute(e, w, b, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	replacement := b
	replacement.ProcessCreated++
	if route.consume(e, w, replacement, token) == nil || route.consume(e, manageipc.NewID(), b, token) == nil ||
		route.consume(e, w, b, manageipc.NewNonce()) == nil {
		t.Fatal("route stolen")
	}
	if route.consume(e, w, b, token) != nil || route.consume(e, w, b, token) == nil {
		t.Fatal("route replay")
	}
	body := manageipc.SDPIntent{RouteID: e.InstanceID}
	if !matchesRoute(body, e.InstanceID) || matchesRoute(body, manageipc.NewID()) || matchesRoute(manageipc.Empty{}, e.InstanceID) {
		t.Fatal("route ID not bound to intent")
	}
}

func TestConsoleEpoch(t *testing.T) {
	var state Console
	sample, _ := sampleLease()
	u := sample.ConsoleUser
	if _, err := state.acquire(); err == nil {
		t.Fatal("uninitialized console")
	}
	for name, change := range map[string]func(*ConsoleUser){
		"unknown":    func(v *ConsoleUser) { v.SessionID = UnknownConsole },
		"locked":     func(v *ConsoleUser) { v.Locked = true },
		"transition": func(v *ConsoleUser) { v.Switching = true },
		"session":    func(v *ConsoleUser) { v.SessionID++ },
		"logon":      func(v *ConsoleUser) { v.LogonSID += "1" },
		"user":       func(v *ConsoleUser) { v.UserSID += "1" },
		"auth":       func(v *ConsoleUser) { v.AuthID++ },
	} {
		epoch := state.Update(u)
		old := state.lease
		if epoch == 0 || state.Update(u) != epoch || old.ctx.Err() != nil {
			t.Fatal("unstable identity")
		}
		v := u
		change(&v)
		if state.Update(v) <= epoch || old.ctx.Err() != context.Canceled {
			t.Fatal("lease survived", name)
		}
		if !v.valid() && state.lease.ctx.Err() == nil {
			t.Fatal("invalid login active", name)
		}
	}
	state.Update(u)
	prev := state.lease
	state.Invalidate()
	if prev.ctx.Err() == nil || state.Update(u) <= prev.epoch {
		t.Fatal("Worker replacement reused epoch")
	}
	state.Invalidate()
	foreign := u
	if foreign.SessionID == windows.WTSGetActiveConsoleSessionId() {
		foreign.SessionID++
	}
	epoch := state.Update(foreign)
	if _, err := state.acquire(); err == nil || state.lease.ctx.Err() == nil || state.Update(foreign) <= epoch {
		t.Fatal("physical console mismatch did not permanently fence epoch")
	}
	state.Invalidate()
}
