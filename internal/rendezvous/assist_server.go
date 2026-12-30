package rendezvous

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

func (c *ServerConfig) assistDefaults() {
	if c.AssistMaxConns <= 0 {
		c.AssistMaxConns = 256
	}
	if c.AssistMaxSlots <= 0 {
		c.AssistMaxSlots = 128
	}
	if c.AssistMaxReservations <= 0 {
		c.AssistMaxReservations = 64
	}
	if c.AssistCreateRatePerMin <= 0 {
		c.AssistCreateRatePerMin = 3
	}
	if c.AssistJoinRatePerMin <= 0 {
		c.AssistJoinRatePerMin = 10
	}
	if c.AssistMaxFailuresPerSlot == 0 {
		c.AssistMaxFailuresPerSlot = 5
	}
	if c.AssistReservationTTL <= 0 {
		c.AssistReservationTTL = 10 * time.Second
	}
}

// The directory lock serializes slot changes and insertion into each peer's
// outbound FIFO. Neither reads nor writes to sockets hold it.
type assistDirectory struct {
	cfg ServerConfig

	mu           sync.Mutex
	peers        map[*assistPeer]struct{} // includes upgrades, idle connections and consumed pairs
	slots        map[string]*assistSlot
	reservations int
	outBytes     int
	buckets      map[netip.Prefix]*assistBucket
	nextSweep    time.Time

	closed bool
	stop   chan struct{}
	wg     sync.WaitGroup
}

type assistSlot struct {
	route      string
	expires    time.Time
	host       *assistPeer
	helper     *assistPeer
	attempt    string
	reservedTo time.Time
	consumed   bool
	released   map[string]bool // bounded by AssistMaxFailuresPerSlot
}

func newAssistDirectory(cfg ServerConfig) *assistDirectory {
	if !cfg.AssistEnable {
		return nil
	}
	d := &assistDirectory{
		cfg:     cfg,
		peers:   make(map[*assistPeer]struct{}),
		slots:   make(map[string]*assistSlot),
		buckets: make(map[netip.Prefix]*assistBucket),
		stop:    make(chan struct{}),
	}
	d.wg.Go(d.sweep)
	return d
}

func (d *assistDirectory) sweep() {
	ticker := time.NewTicker(min(time.Second, max(time.Millisecond, d.cfg.AssistReservationTTL)))
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
			d.mu.Lock()
			d.expireLocked(time.Now())
			d.mu.Unlock()
		}
	}
}

func (d *assistDirectory) expireLocked(now time.Time) {
	for _, s := range d.slots {
		switch {
		case !now.Before(s.expires):
			d.rejectLocked(s.host, "assist_unavailable")
		case s.helper != nil && !now.Before(s.reservedTo):
			d.releaseLocked(s)
		}
	}
}

// Explicit release, a helper disconnect and expiry all retire exactly one
// reservation. Remember the attempt so late host data cannot cross sessions.
func (d *assistDirectory) releaseLocked(s *assistSlot) {
	s.helper.stopLocked()
	s.helper = nil
	d.reservations--
	s.released[s.attempt] = true
	if len(s.released) >= int(d.cfg.AssistMaxFailuresPerSlot) {
		d.rejectLocked(s.host, "assist_slot_locked")
		return
	}
	d.sendLocked(s.host, assistMessage{Type: "released", Attempt: s.attempt})
}

func (d *assistDirectory) disconnectLocked(p *assistPeer) {
	s := p.slot
	if s == nil {
		p.stopLocked()
		return
	}
	if !s.consumed {
		if p == s.helper {
			d.releaseLocked(s)
			return
		}
		delete(d.slots, s.route)
		if s.helper != nil {
			d.reservations--
		}
	}
	s.host.stopLocked()
	if s.helper != nil {
		s.helper.stopLocked()
	}
}

func (d *assistDirectory) rejectLocked(p *assistPeer, code string) {
	raw, _ := marshalAssist(assistMessage{Type: "error", Code: code})
	d.enqueueLocked(p, raw)
	d.disconnectLocked(p)
}

func (d *assistDirectory) sendLocked(p *assistPeer, m assistMessage) bool {
	raw, err := marshalAssist(m)
	if err != nil || !d.enqueueLocked(p, raw) {
		d.disconnectLocked(p)
		return false
	}
	return true
}

func (d *assistDirectory) dispatch(p *assistPeer, raw []byte) bool {
	m, err := parseAssist(raw)
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	d.expireLocked(now)
	if p.stopped {
		return false
	}
	if err != nil {
		d.rejectLocked(p, "assist_unsupported")
		return false
	}
	if p.slot == nil {
		d.openLocked(p, m, now)
		return !p.stopped
	}

	s := p.slot
	host := p == s.host
	if host && s.released[m.Attempt] && (m.Type == "release" || m.Type == "consume" || m.Type == "data") {
		// Already acknowledged when the reservation expired or the helper left.
		return true
	}
	match := s.helper != nil && m.Attempt == s.attempt
	switch {
	case m.Type == "close" || m.Type == "cancel" && host && !s.consumed:
		d.disconnectLocked(p)
	case m.Type == "refresh" && host && m.Route == s.route:
		// A refresh already in flight at consume must never republish the slot.
		if !s.consumed {
			s.expires = now.Add(time.Duration(m.TTL) * time.Second)
			d.sendLocked(p, assistMessage{Type: "refreshed", TTL: m.TTL})
		}
	case m.Type == "data" && match:
		to := s.host
		if host {
			to = s.helper
		}
		if !d.enqueueLocked(to, raw) {
			d.disconnectLocked(to)
		}
	case m.Type == "consume" && host && match && !s.consumed:
		delete(d.slots, s.route)
		d.reservations--
		s.consumed = true
		msg := assistMessage{Type: "consumed", Attempt: s.attempt}
		if d.sendLocked(s.host, msg) {
			d.sendLocked(s.helper, msg)
		}
	case m.Type == "release" && host && match && !s.consumed:
		d.releaseLocked(s)
	default:
		d.rejectLocked(p, "assist_unsupported")
	}
	return !p.stopped
}

func (d *assistDirectory) openLocked(p *assistPeer, m assistMessage, now time.Time) {
	s := d.slots[m.Route]
	switch m.Type {
	case "create":
		if !p.allow(true, d.cfg, now) {
			d.rejectLocked(p, "assist_rate_limited")
			return
		}
		if s != nil || len(d.slots) >= d.cfg.AssistMaxSlots {
			d.rejectLocked(p, "assist_unavailable")
			return
		}
		p.slot = &assistSlot{
			host: p, route: m.Route, expires: now.Add(time.Duration(m.TTL) * time.Second),
			released: make(map[string]bool),
		}
		d.slots[m.Route] = p.slot
		d.sendLocked(p, assistMessage{Type: "created", TTL: m.TTL})
	case "join":
		if !p.allow(false, d.cfg, now) {
			d.rejectLocked(p, "assist_rate_limited")
			return
		}
		if s == nil || s.helper != nil || s.released[m.Attempt] || d.reservations >= d.cfg.AssistMaxReservations {
			d.rejectLocked(p, "assist_unavailable")
			return
		}
		p.slot, s.helper, s.attempt = s, p, m.Attempt
		s.reservedTo = now.Add(d.cfg.AssistReservationTTL)
		d.reservations++
		msg := assistMessage{Type: "reserved", Attempt: s.attempt}
		if d.sendLocked(s.host, msg) {
			d.sendLocked(p, msg)
		}
	case "close":
		p.stopLocked()
	default:
		d.rejectLocked(p, "assist_unsupported")
	}
}

func (d *assistDirectory) handleWS(w http.ResponseWriter, r *http.Request) {
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "bad remote address", http.StatusBadRequest)
		return
	}
	p, status := d.admit(addr.Addr(), time.Now())
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	defer d.remove(p)

	// Register immediately after hijack. The HTTP 101 write can itself stall.
	ws, err := upgradeWS(w, r, defaultMaxWSMessage, func(conn net.Conn) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.closed {
			return false
		}
		p.abort = func() { abortStream(conn) }
		d.wg.Add(1)
		return true
	})
	if err != nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	p.ws = ws
	p.abort = ws.Abort
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.writeLoop(p)
	}()
	ws.allowFrame = frameBudget(d.cfg.MsgRatePerMin)
	_ = ws.SetReadDeadline(time.Now().Add(d.cfg.AuthTimeout))
	refresh := func() {
		_ = ws.SetReadDeadline(time.Now().Add(d.cfg.PingInterval + d.cfg.PongTimeout))
	}
	for {
		raw, err := ws.ReadTextMessage()
		if err != nil {
			d.mu.Lock()
			d.disconnectLocked(p)
			d.mu.Unlock()
			ws.Abort()
			break
		}
		if !d.dispatch(p, raw) {
			break
		}
		ws.SetOnPong(refresh)
		refresh()
	}
	<-done
}

func (d *assistDirectory) closeAll() {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.stop)
	}
	var aborts []func()
	for p := range d.peers {
		p.stopLocked()
		if p.abort != nil {
			aborts = append(aborts, p.abort)
		}
	}
	clear(d.slots)
	d.reservations = 0
	d.mu.Unlock()

	for _, abort := range aborts {
		abort()
	}
	d.wg.Wait()
}
