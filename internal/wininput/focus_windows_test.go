package wininput

import (
	"landremote/internal/hostaccess"
	"testing"
	"time"
)

func TestFocusObserverDefaultDenyAndReuse(t *testing.T) {
	var o FocusObserver
	now := time.Now()
	id := FocusIdentity{"test", hostaccess.UserDesktop, 1, 2, 3, 4, 5}
	if o.Observe(now, id, nil) != 0 {
		t.Fatal("uncertified")
	}
	cert := func(FocusIdentity) bool { return true }
	gen := o.Observe(now, id, cert)
	o.Associate(now, 7, 9)
	id.Created++
	if o.Observe(now, id, cert) == gen || o.Target(now, 7, 9) != 0 {
		t.Fatal("reused handle")
	}
	id.Desktop = hostaccess.LoginScreen
	if o.Observe(now, id, cert) != 0 {
		t.Fatal("secure desktop")
	}
}
