package main

import (
	"context"
	"encoding/json/v2"

	"errors"
	"os"
	"reflect"
	"sync"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/rendezvous"
)

const (
	signalHeartbeat = time.Second
	// The sole pipe writer also sends to WSS (5s write deadline). Allow the
	// relay to finish and its ack to arrive before declaring the pipe dead.
	relayAckTimeout   = 8 * time.Second
	viewerReadTimeout = relayAckTimeout + 2*signalHeartbeat
)

var errRelaySend = errors.New("worker could not send signaling relay")

type workbenchFrame struct {
	Relay             *rendezvous.RelayMessage `json:",omitempty"`
	Ack               *bool                    `json:",omitempty"`
	Connected, Online bool
}

// On Windows the server's overlapped os.File shares a file offset between
// reads and writes, even for a pipe. Give the sole writer exclusive access
// without making it wait for a quiet viewer to send another request.
type viewerPipe struct {
	workbenchConn
	ioMu sync.RWMutex
}

func (p *viewerPipe) Read(b []byte) (int, error) {
	for {
		p.ioMu.RLock()
		n, err := p.workbenchConn.Read(b)
		p.ioMu.RUnlock()
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		// The only read deadline after the handshake is the writer's
		// interrupt. Preserve partial progress for io.ReadFull.
		if n != 0 {
			return n, nil
		}
	}
}

func (p *viewerPipe) writeFrame(frame workbenchFrame) error {
	if err := p.SetReadDeadline(time.Now()); err != nil {
		return err
	}
	p.ioMu.Lock()
	defer p.ioMu.Unlock()
	if err := p.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	return writeWorkbench(p.workbenchConn, frame)
}

// Only signed controller traffic to this exact pairing and session is
// accepted. The worker never signs or retargets envelopes.
func viewerEnvelope(r *residentRun, peer rendezvous.PeerRecord, session string, e rendezvous.Envelope) bool {
	switch e.Kind {
	case rendezvous.KindHello:
		if session != "" && e.SessionID != session {
			return false
		}
	case rendezvous.KindOffer, rendezvous.KindVideoPath, rendezvous.KindInputPath, rendezvous.KindBye:
		if session == "" || e.SessionID != session {
			return false
		}
	default:
		return false
	}
	id := r.host.id
	if e.SessionID == "" || rendezvous.VerifyEnvelope(e, id.Public, id.DeviceID, peer.DeviceID, time.Now()) != nil {
		return false
	}
	current, _, err := r.host.store.CheckAllowed(peer.DeviceID)
	return err == nil && samePair(peer, current)
}

func validLazyHello(hello rendezvous.VideoHello) bool {
	return !hello.ClipboardLazyFiles || (!hello.ReadOnly && hello.Clipboard && hello.FileTransfer && hello.ClipboardVersion == clipboardwire.Version2)
}

func replacementHelloAllowed(next, limit rendezvous.VideoHello) bool {
	return (next.HostUpdate == 0 || next.HostUpdate == 1 && limit.HostUpdate == 1) &&
		sameMobileHello(next, limit) && validLazyHello(next) && (!next.ClipboardLazyFiles || limit.ClipboardLazyFiles) &&
		next.Video && limit.Video && (!limit.ReadOnly || next.ReadOnly) &&
		(!next.Audio || limit.Audio) && (!next.Display || limit.Display) &&
		(!next.Clipboard || limit.Clipboard) && (!next.FileTransfer || limit.FileTransfer) &&
		(next.ClipboardVersion == 0 || next.ClipboardVersion == limit.ClipboardVersion)
}

func serveWorkbenchViewer(ctx context.Context, c workbenchConn, r *residentRun, id string) {
	reject := func() { _ = writeWorkbench(c, workbenchReply{Version: 1, Code: "viewer-unavailable"}) }
	peer, pub, err := r.host.store.CheckAllowed(id)
	if err != nil || peer.Role != rendezvous.RoleHost {
		reject()
		return
	}
	route, release, err := r.router.reserveViewer(ctx, id, true)
	if err != nil {
		reject()
		return
	}
	defer release()
	if writeWorkbench(c, workbenchReply{Version: 1, Code: "ok", Connected: route.Connected(), Online: route.PeerOnline(id)}) != nil || c.SetReadDeadline(time.Time{}) != nil {
		return
	}
	// One writer owns the pipe. A separate reader detects EOF even when
	// signaling is quiet. Its one outstanding request is acknowledged in order.
	pipe := &viewerPipe{workbenchConn: c}
	incoming := make(chan rendezvous.Envelope, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var e rendezvous.Envelope
			if readWorkbench(pipe, &e, 64<<10) != nil {
				return
			}
			select {
			case incoming <- e:
			default:
				return
			}
		}
	}()
	ticker := time.NewTicker(signalHeartbeat)
	defer ticker.Stop()
	var session string
	var request, limit rendezvous.VideoHello
	var ended hostVideoEnd
	var updateID string
	var updateTarget string
	var transferEpoch uint64
	var updateOffered bool
	guard := rendezvous.NewReplayGuard()
	for {
		var frame workbenchFrame
		select {
		case <-route.ctx.Done():
			return
		case <-done:
			return
		case e := <-incoming:
			// Keep the pipe and its peer reservation. Only the paired host
			// can authorize switching the route to a different signed HELLO.
			pin := session
			if (ended == rendezvous.ByeReconnectTimeout || ended == rendezvous.ByeHostUpdating) && e.Kind == rendezvous.KindHello && e.SessionID != session {
				pin = ""
			}
			if !viewerEnvelope(r, peer, pin, e) {
				return
			}
			if e.Kind == rendezvous.KindHello {
				var hello rendezvous.VideoHello
				if rendezvous.DecodeVideoLeg(e.Payload, &hello) != nil || !validLazyHello(hello) || !validUpdateHello(hello) {
					return
				}
				if pin == "" {
					if hello.ResumeUpdateID != updateID || session != "" && !replacementHelloAllowed(hello, limit) {
						return
					}
					session, request, limit, ended = e.SessionID, hello, hello, ""
					updateID, updateTarget, transferEpoch = "", "", 0
					updateOffered = false
				} else if !reflect.DeepEqual(hello, request) {
					return // a retry cannot change the original request
				}
			} else if e.Kind == rendezvous.KindBye {
				ended = rendezvous.ByeLocalClose
			} else if e.Kind == rendezvous.KindOffer && e.Epoch > transferEpoch {
				transferEpoch = e.Epoch
				var offer rendezvous.SDPPayload
				updateOffered = rendezvous.DecodeVideoLeg(e.Payload, &offer) == nil && offer.ControlMode == "desktop" && offer.Caps[rendezvous.CapHostUpdate]
			}
			// A failed WSS write is retryable on this same viewer reservation.
			ok := route.SendRelay(id, e) == nil
			frame.Ack = &ok
		case m := <-route.Incoming():
			e := m.Envelope
			if m.From == id && e.SessionID == session && (e.Kind == rendezvous.KindBye || e.Kind == rendezvous.KindReady) &&
				rendezvous.VerifyEnvelope(e, pub, id, r.host.id.DeviceID, time.Now()) == nil {
				switch e.Kind {
				case rendezvous.KindReady:
					var ready rendezvous.VideoReady
					if e.Epoch == 1 && rendezvous.DecodeVideoLeg(e.Payload, &ready) == nil && validControlMode(ready.ControlMode) {
						limit = agreedVideoCapabilities(limit, ready)
						if status := remoteStatus(request, ready); status.Eligible {
							updateTarget = status.TargetVersion
						}
					}
				case rendezvous.KindBye:
					// A delayed timeout cannot undo a revocation or local close.
					if ended == "" || ended == rendezvous.ByeReconnectTimeout {
						ended = parseHostVideoEnd(e.Payload)
						// This router cannot see the authenticated DataChannel.
						// Require independently signed authorization for one SID
						// change. The viewer also binds the operation and ACK.
						var bye rendezvous.ByePayload
						if updateOffered && updateTarget != "" && transferEpoch > 0 && transferEpoch != ^uint64(0) &&
							e.Epoch == transferEpoch+1 && e.Attempt == 0 && json.Unmarshal(e.Payload, &bye, json.RejectUnknownMembers(true)) == nil &&
							bye.Reason == rendezvous.ByeHostUpdating && bye.TargetVersion == updateTarget && validMaintenanceID(bye.UpdateID) &&
							bye.RetryAfterMS >= 1000 && bye.RetryAfterMS <= 30000 && guard.CheckNonce(id, session, e.Nonce, time.Now()) == nil {
							ended, updateID = rendezvous.ByeHostUpdating, bye.UpdateID
						}
					}
				}
			}
			frame.Relay = &m
		case <-ticker.C:
		}
		frame.Connected, frame.Online = route.Connected(), route.PeerOnline(id)
		if pipe.writeFrame(frame) != nil {
			return
		}
	}
}

type workbenchSignalTransport struct {
	peer              string
	c                 workbenchConn
	in                chan rendezvous.RelayMessage
	events            chan rendezvous.ClientEvent
	ack               chan bool
	done              chan struct{}
	send              sync.Mutex
	mu                sync.Mutex
	connected, online bool
	changed           chan struct{}
}

var _ signalTransport = (*workbenchSignalTransport)(nil)

func openWorkbenchSignal(ctx context.Context, dial workbenchDialer, peer string, cancel context.CancelFunc) (signalTransport, func(), error) {
	reply, c, err := requestWorkbench(ctx, dial, workbenchRequest{Op: "open-viewer", Peer: peer})
	if err != nil {
		return nil, nil, err
	}
	if reply.Code != "ok" {
		c.Close()
		return nil, nil, errors.New("viewer route rejected")
	}
	t := &workbenchSignalTransport{
		peer: peer, c: c, connected: reply.Connected, online: reply.Online,
		in: make(chan rendezvous.RelayMessage, 64), events: make(chan rendezvous.ClientEvent, 32),
		ack: make(chan bool, 1), done: make(chan struct{}), changed: make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	go func() {
		defer stop()
		defer cancel()
		defer close(t.done)
		defer t.observe(false, false)
		defer c.Close()
		for {
			var f workbenchFrame
			if c.SetReadDeadline(time.Now().Add(viewerReadTimeout)) != nil || readWorkbench(c, &f, 1<<20) != nil {
				return
			}
			t.observe(f.Connected, f.Online)
			if f.Ack != nil {
				select {
				case t.ack <- *f.Ack:
				default:
					return
				}
			}
			if f.Relay != nil {
				if f.Relay.From != peer {
					return
				}
				select {
				case t.in <- *f.Relay:
				default:
					return
				}
			}
		}
	}()
	return t, func() { c.Close(); <-t.done }, nil
}

func (t *workbenchSignalTransport) observe(connected, online bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	emit := func(kind rendezvous.ClientEventType, id string) {
		select {
		case t.events <- rendezvous.ClientEvent{Type: kind, Peer: id}:
		default:
		}
	}
	if t.connected != connected {
		t.connected = connected
		close(t.changed)
		t.changed = make(chan struct{})
		if connected {
			emit(rendezvous.EventSignalUp, "")
		} else {
			emit(rendezvous.EventSignalDown, "")
		}
	}
	if t.online != online {
		t.online = online
		if online {
			emit(rendezvous.EventPeerOnline, t.peer)
		} else {
			emit(rendezvous.EventPeerOffline, t.peer)
		}
	}
}
func (t *workbenchSignalTransport) Incoming() <-chan rendezvous.RelayMessage { return t.in }
func (t *workbenchSignalTransport) Events() <-chan rendezvous.ClientEvent    { return t.events }

// PeerStatusTracker already maintains the pinned host subscription.
func (t *workbenchSignalTransport) Watch(string) {}
func (t *workbenchSignalTransport) Connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}
func (t *workbenchSignalTransport) PeerOnline(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return id == t.peer && t.online
}
func (t *workbenchSignalTransport) WaitConnected(ctx context.Context) error {
	for {
		t.mu.Lock()
		up, changed := t.connected, t.changed
		t.mu.Unlock()
		if up {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.done:
			return errWorkbench
		case <-changed:
		}
	}
}
func (t *workbenchSignalTransport) SendRelay(id string, e rendezvous.Envelope) error {
	if id != t.peer || e.To != id {
		return errWorkbench
	}
	t.send.Lock()
	defer t.send.Unlock()
	if err := writeWorkbench(t.c, e); err != nil {
		t.c.Close()
		return err
	}
	select {
	case ok := <-t.ack:
		if !ok {
			return errRelaySend
		}
		return nil
	case <-t.done: // Context cancellation closes the pipe and stops the reader.
	case <-time.After(relayAckTimeout):
		// A late ack could otherwise be mistaken for the next request's ack.
		t.c.Close()
	}
	return errWorkbench
}
