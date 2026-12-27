package audio

import (
	"sync"
	"testing"
)

func TestMuteStateConcurrentRevision(t *testing.T) {
	var m MuteState
	if m.Load() != (MuteSnapshot{}) || m.Set(false) != (MuteSnapshot{}) {
		t.Fatal("initial unmuted state must be revision zero")
	}
	const workers, iterations = 8, 1000
	var wg sync.WaitGroup
	start := make(chan struct{})
	changes := make(chan MuteSnapshot, workers*iterations)
	for range workers {
		wg.Go(func() {
			<-start
			for range iterations {
				change := m.Toggle()
				changes <- change
				s := m.Load()
				if s.Revision < change.Revision || s.Muted != (s.Revision%2 == 1) {
					t.Errorf("torn or stale publication %+v after %+v", s, change)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	close(changes)
	seen := make(map[uint64]bool)
	for s := range changes {
		if seen[s.Revision] || s.Revision == 0 || s.Revision > uint64(cap(changes)) || s.Muted != (s.Revision%2 == 1) {
			t.Fatalf("invalid toggle %+v", s)
		}
		seen[s.Revision] = true
	}
	if len(seen) != cap(changes) || m.Load() != (MuteSnapshot{Revision: workers * iterations}) {
		t.Fatalf("lost update: %d distinct revisions, final %+v", len(seen), m.Load())
	}

	// Racing identical absolute commands should publish exactly one change.
	want := MuteSnapshot{Revision: workers*iterations + 1, Muted: true}
	for range workers {
		wg.Go(func() {
			if got := m.Set(true); got != want {
				t.Errorf("Set(true) = %+v, want %+v", got, want)
			}
		})
	}
	wg.Wait()
	if got := m.Load(); got != want {
		t.Fatalf("final state %+v, want %+v", got, want)
	}
}
