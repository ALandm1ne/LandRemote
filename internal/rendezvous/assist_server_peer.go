package rendezvous

import (
	"net/http"
	"net/netip"
	"time"
)

const (
	assistMaxBuckets    = 8192
	assistMaxPerIP      = 8
	assistQueueFrames   = 16
	assistQueueBytes    = 256 << 10
	assistAllQueueBytes = 32 << 20
)

// These counters are independent of the enrolled device service. A single
// bounded map holds the three token buckets for each address or IPv6 /64.
type assistBucket struct {
	active                int
	connect, create, join ipBucket
}

type assistPeer struct {
	ws      *WSConn
	abort   func()
	limits  []*assistBucket
	slot    *assistSlot
	out     chan []byte
	stopped bool
	frames  int
	bytes   int
}

func (d *assistDirectory) admit(ip netip.Addr, now time.Time) (*assistPeer, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || len(d.peers) >= d.cfg.AssistMaxConns {
		return nil, http.StatusServiceUnavailable
	}
	if !now.Before(d.nextSweep) {
		d.nextSweep = now.Add(time.Minute)
		for k, b := range d.buckets {
			if b.active == 0 && now.Sub(b.connect.last) >= 5*time.Minute {
				delete(d.buckets, k)
			}
		}
	}

	ip = ip.Unmap().WithZone("")
	keys := []netip.Prefix{netip.PrefixFrom(ip, ip.BitLen())}
	if ip.Is6() {
		keys = []netip.Prefix{netip.PrefixFrom(ip, 64).Masked(), keys[0]}
	}
	var limits []*assistBucket
	for _, key := range keys {
		b := d.buckets[key]
		if b == nil {
			if len(d.buckets) >= assistMaxBuckets {
				return nil, http.StatusTooManyRequests
			}
			b = &assistBucket{
				connect: ipBucket{60, now},
				create:  ipBucket{2, now},
				join:    ipBucket{3, now},
			}
			d.buckets[key] = b
		}
		if b.active >= assistMaxPerIP || !b.connect.take(now, 60, 60, 1) {
			return nil, http.StatusTooManyRequests
		}
		limits = append(limits, b)
	}
	for _, b := range limits {
		b.active++
	}
	p := &assistPeer{limits: limits, out: make(chan []byte, assistQueueFrames)}
	d.peers[p] = struct{}{}
	return p, 0
}

func (p *assistPeer) allow(create bool, cfg ServerConfig, now time.Time) bool {
	for _, b := range p.limits {
		if create {
			if !b.create.take(now, float64(cfg.AssistCreateRatePerMin), 2, 1) {
				return false
			}
		} else if !b.join.take(now, float64(cfg.AssistJoinRatePerMin), 3, 1) {
			return false
		}
	}
	return true
}

// Charge the in-flight write against both caps until the socket accepts it.
func (d *assistDirectory) enqueueLocked(p *assistPeer, raw []byte) bool {
	if p.stopped || p.frames >= assistQueueFrames || p.bytes+len(raw) > assistQueueBytes ||
		d.outBytes+len(raw) > assistAllQueueBytes {
		return false
	}
	p.frames++
	p.bytes += len(raw)
	d.outBytes += len(raw)
	p.out <- raw
	return true
}

func (p *assistPeer) stopLocked() {
	if !p.stopped {
		p.stopped = true
		p.slot = nil
		close(p.out)
	}
}

func (d *assistDirectory) remove(p *assistPeer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.peers, p)
	for _, b := range p.limits {
		b.active--
	}
	// The writer has exited. Discard any undelivered frames on a broken socket.
	d.outBytes -= p.bytes
	if p.abort != nil {
		d.wg.Done()
	}
}

func (d *assistDirectory) writeLoop(p *assistPeer) {
	defer p.ws.Abort()
	ticker := time.NewTicker(d.cfg.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case raw, ok := <-p.out:
			if !ok {
				return
			}
			err := p.ws.WriteText(raw)
			d.mu.Lock()
			p.frames--
			p.bytes -= len(raw)
			d.outBytes -= len(raw)
			d.mu.Unlock()
			if err != nil {
				return
			}
		case <-ticker.C:
			if p.ws.WritePing([]byte("lr")) != nil {
				return
			}
		}
	}
}
