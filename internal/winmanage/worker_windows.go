package winmanage

import (
	"context"
	"crypto/subtle"
	"sync"
	"time"

	"landremote/internal/manageipc"
)

// Route is created from a supervisor-approved viewer launch. An interrupted
// handshake burns its ticket. Reconnecting requires a fresh authorization.
type Route struct {
	mu          sync.Mutex
	endpoint    Endpoint
	workerEpoch string
	viewer      Binding
	expiry      time.Time
	token       string
}

func NewRoute(e Endpoint, workerEpoch string, viewer Binding, expiry time.Time) (*Route, string, error) {
	if _, err := e.Name(); err != nil || e.Channel != manageipc.View ||
		viewer.InstallationID != e.InstallationID || viewer.Class != ViewerProcess ||
		viewer.PID == 0 || viewer.ProcessCreated == 0 || !manageipc.ValidID(workerEpoch) ||
		!time.Now().Before(expiry) {
		return nil, "", ErrIdentity
	}
	token := manageipc.NewNonce()
	return &Route{endpoint: e, workerEpoch: workerEpoch, viewer: viewer, expiry: expiry, token: token}, token, nil
}

func (r *Route) consume(e Endpoint, workerEpoch string, binding Binding, token string) error {
	if r == nil {
		return ErrIdentity
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.endpoint != e || r.workerEpoch != workerEpoch || r.viewer != binding || !time.Now().Before(r.expiry) ||
		r.token == "" || subtle.ConstantTimeCompare([]byte(r.token), []byte(token)) != 1 {
		return ErrIdentity
	}
	r.token = ""
	return nil
}

func matchesRoute(body any, id string) bool {
	switch v := body.(type) {
	case manageipc.HelloIntent:
		return v.RouteID == id
	case manageipc.SDPIntent:
		return v.RouteID == id
	case manageipc.ReadyIntent:
		return v.RouteID == id
	case manageipc.PathIntent:
		return v.RouteID == id
	case manageipc.ByeIntent:
		return v.RouteID == id
	case manageipc.StaleIntent:
		return v.RouteID == id
	}
	return false
}

func leaseFor(c *Console, ch manageipc.Channel) (consoleLease, error) {
	// An authenticated SYSTEM maintainer may need offline reconciliation
	// before sign-in. Interactive maintenance still requires a live console.
	if ch == manageipc.Maint && c == nil {
		return consoleLease{ctx: context.Background()}, nil
	}
	return c.acquire()
}

func capacity(ch manageipc.Channel) int {
	switch ch {
	case manageipc.Control:
		return 16
	case manageipc.Emergency, manageipc.Admin:
		return 4
	case manageipc.Worker, manageipc.Maint:
		return 2
	case manageipc.View:
		return 1
	}
	return 0
}

type principal struct {
	user, logon string
	auth        uint64
}

// A distinct admission object per listener keeps ordinary writes, emergency
// execution, and cancellation independent. Admin commits are serialized.
type admission struct {
	mu      sync.Mutex
	pending map[principal]int
	slots   chan struct{}
	worker  chan struct{}
}

func newAdmission(channel manageipc.Channel) *admission {
	n := capacity(channel)
	switch channel {
	case manageipc.Control:
		n = 64
	case manageipc.Admin, manageipc.Worker:
		n = 1
	}
	return &admission{pending: make(map[principal]int), slots: make(chan struct{}, n), worker: make(chan struct{}, 1)}
}

func (a *admission) take(ctx context.Context, c Caller) (func(), bool) {
	p := principal{c.UserSID, c.LogonSID, c.AuthID}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || a.pending[p] >= 4 {
		return nil, false
	}
	select {
	case a.slots <- struct{}{}:
		a.pending[p]++
	default:
		return nil, false
	}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		<-a.slots
		if a.pending[p]--; a.pending[p] == 0 {
			delete(a.pending, p)
		}
	}, true
}
