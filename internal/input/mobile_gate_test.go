package input

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestMobileExecutionOwner(t *testing.T) {
	var g MobileGate
	if !g.Claim() || g.Claim() {
		t.Fatal("owner")
	}
	g.Finish()
	if !g.Claim() {
		t.Fatal("reopen")
	}
	g.Close()
	if !g.Closed() || g.Claim() {
		t.Fatal("inflight")
	}
	g.Finish()
	if g.Claim() {
		t.Fatal("closed")
	}
	for range 100 {
		var retired, active atomic.Bool
		gate := MobileGate{cleanup: func() {
			if active.Load() || retired.Swap(true) {
				t.Error("cleanup ownership")
			}
		}}
		var wg sync.WaitGroup
		wg.Go(func() {
			if gate.Claim() {
				active.Store(true)
				if retired.Load() {
					t.Error("post-close")
				}
				active.Store(false)
				gate.Finish()
			}
		})
		wg.Go(gate.Close)
		wg.Wait()
		if !retired.Load() || gate.Claim() {
			t.Fatal("not retired")
		}
	}
}
