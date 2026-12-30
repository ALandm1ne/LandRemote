package winupdate

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// ServiceWatch owns only the original user's restoration channel. It has no
// connection to the privileged executor and cannot authorize installation.
type ServiceWatch struct {
	mu   sync.Mutex
	conn net.Conn
}

// Commit tells the watcher the service acknowledged a durable handoff.
// Observation errors must not cause another installation or a UAC fallback.
func (w *ServiceWatch) Commit() error { return w.decide("observe", "observing") }

// A missing commit receipt does not authorize desktop exit or relaunch.
// Keep the pending journal and observe only the protected result.
func (w *ServiceWatch) ObserveUnknown() error { return w.decide("uncertain", "observing") }

func (w *ServiceWatch) Abort() error { return w.decide("abort", "aborted") }

func (w *ServiceWatch) decide(kind, reply string) error {
	w.mu.Lock()
	c := w.conn
	w.conn = nil
	w.mu.Unlock()
	if c == nil {
		if kind == "abort" {
			return nil
		}
		return errors.New("service watcher already closed")
	}
	defer c.Close()
	return exchange(context.Background(), c, message{Kind: kind, ProtocolVersion: ProtocolVersionV2}, reply, 3*time.Second)
}
