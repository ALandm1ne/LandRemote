package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"landremote/internal/rendezvous"
)

const (
	probeRequest  = `{"command":"probe_peer_statuses"}`
	emptyStatuses = `{"ok":true,"statuses":[],"retryable":false}`
)

func unknownStatusJSON(id string, retryable bool) string {
	return fmt.Sprintf(`{"ok":true,"statuses":[{"peer_id":%q,"state":"unknown","desktop_state":"","control_mode":"","app_version":"","updated_at":0}],"retryable":%t}`, id, retryable)
}

func addStatusHost(t *testing.T, c *Client) *rendezvous.Identity {
	t.Helper()
	host, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	loopbackCheck(t, c.store.Upsert(rendezvous.PeerRecord{
		DeviceID: host.DeviceID, PubKey: base64.StdEncoding.EncodeToString(host.Public),
		Role: rendezvous.RoleHost, PairedAt: 123, Revoked: new(bool),
	}))
	return host
}

func TestProbePeerStatusesRequest(t *testing.T) {
	secrets := newMemorySecrets()
	c := openStoredClient(t, t.TempDir(), secrets)
	for _, bad := range []string{
		`{"command":"probe_peer_statuses","peer_id":null}`,
		`{"command":"probe_peer_statuses","timeout":1}`,
		`{"command":"probe_peer_statuses","command":"probe_peer_statuses"}`,
		`{"command":"probe_peer_statuses"}{}`,
	} {
		if got := c.Request(bad); got != invalid {
			t.Fatalf("accepted %s: %s", bad, got)
		}
	}
	if got := c.Request(probeRequest); got != emptyStatuses {
		t.Fatal(got)
	}
	host := addStatusHost(t, c)
	revoked := addStatusHost(t, c)
	_, err := c.store.SetRevoked(revoked.DeviceID, true, 0)
	loopbackCheck(t, err)
	pending := addStatusHost(t, c)
	rec, _, err := c.store.CheckAllowed(pending.DeviceID)
	loopbackCheck(t, err)
	loopbackCheck(t, c.store.pairPeer(rec, "012345"))
	if c.Request(`{"command":"configure_signal","url":"tcp://192.168.1.3:9000"}`) != success {
		t.Fatal("direct endpoint")
	}
	if c.Request(nativeNetwork) != success {
		t.Fatal("network approval")
	}
	want := unknownStatusJSON(host.DeviceID, false)
	if got := c.Request(probeRequest); got != want {
		t.Fatal(got)
	}
	secrets.locked = true
	if got := c.Request(probeRequest); got != `{"ok":false,"error":"store_locked"}` {
		t.Fatal(got)
	}
}

func TestSignedPeerStatuses(t *testing.T) {
	for _, tc := range []struct {
		payload              rendezvous.HostStatusPayload
		state, desktop, mode string
	}{
		{rendezvous.HostStatusPayload{SessionState: "ordinary-desktop", Ready: true, ControlMode: "desktop"}, "ready", "ordinary-desktop", "desktop"},
		{rendezvous.HostStatusPayload{SessionState: "ordinary-desktop", Ready: true}, "ready", "ordinary-desktop", "read-only"},
		{rendezvous.HostStatusPayload{SessionState: "ordinary-desktop", Busy: true}, "busy", "ordinary-desktop", ""},
		{rendezvous.HostStatusPayload{SessionState: "login-screen", Ready: true, ControlMode: "desktop"}, "restricted", "login-screen", ""},
		{rendezvous.HostStatusPayload{SessionState: "switching"}, "restricted", "unknown", ""},
		{rendezvous.HostStatusPayload{SessionState: "ordinary-desktop"}, "online", "ordinary-desktop", ""},
		{rendezvous.HostStatusPayload{SessionState: "secret", Ready: true}, "online", "unknown", ""},
		{rendezvous.HostStatusPayload{SessionState: "ordinary-desktop", Ready: true, ControlMode: "secret"}, "online", "ordinary-desktop", ""},
	} {
		got := signedPeerStatus("id", tc.payload)
		if got.State != tc.state || got.DesktopState != tc.desktop || got.ControlMode != tc.mode {
			t.Errorf("%+v => %+v", tc.payload, got)
		}
	}
}

func TestPeerStatusVerification(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	host, viewer := addStatusHost(t, c), c.store.identity
	guard := rendezvous.NewReplayGuard()
	now := time.Now()
	presence := rendezvous.PeerPresence{Online: true, Known: true, Version: 4, PresenceToken: rendezvous.PresenceToken{SourceInstanceID: 1, Seq: 4}}
	unsigned := peerStatus{PeerID: host.DeviceID, State: "online"}
	watch := statusWatch{pub: host.Public, row: new(peerStatus), presence: presence}
	sign := func(epoch uint64, at time.Time, updated int64) rendezvous.RelayMessage {
		env, err := rendezvous.SignHostStatus(host, viewer.Public, statusSession, epoch, rendezvous.HostStatusPayload{
			Ready: true, SessionState: "ordinary-desktop", UpdatedAt: updated,
		}, at)
		loopbackCheck(t, err)
		return rendezvous.RelayMessage{From: host.DeviceID, Envelope: env, PresenceVersion: presence.Version, PresenceToken: presence.PresenceToken}
	}
	check := func(m rendezvous.RelayMessage, want string) {
		t.Helper()
		*watch.row = unsigned
		watch.accept(viewer, guard, m, now)
		if watch.row.State != want {
			t.Fatalf("got %+v, wanted %s", watch.row, want)
		}
	}
	valid := sign(7, now, now.Unix())
	bad := valid
	bad.Envelope.Sig = "not-a-signature"
	check(bad, "online")
	bad = valid
	bad.Envelope.Payload = []byte(`{}`)
	check(bad, "online")
	bad = valid
	bad.From = viewer.DeviceID
	check(bad, "online")
	bad = valid
	bad.PresenceToken.SourceInstanceID++
	check(bad, "online")
	check(sign(7, now, now.Unix()-1), "online")
	old := now.Add(-statusLease)
	check(sign(7, old, old.Unix()), "online")
	check(valid, "ready")
	check(valid, "online")
	check(sign(6, now, now.Unix()), "online")
	check(sign(8, now, now.Unix()), "ready")
}

func statusLoopback(t *testing.T, c *Client, handler http.Handler) rendezvous.ClientConfig {
	t.Helper()
	return configureStatusServer(t, c, httptest.NewTLSServer(handler))
}

func configureStatusServer(t *testing.T, c *Client, server *httptest.Server) rendezvous.ClientConfig {
	t.Helper()
	t.Cleanup(server.Close)
	cfg := rendezvous.ClientConfig{URL: "wss://" + server.Listener.Addr().String() + "/v1/ws", CertPin: rendezvous.CertFingerprint(server.Certificate()), Token: "secret-test-token"}
	saveLoopbackProfile(t, c.store.stateDir, rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, URL: cfg.URL, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: cfg.CertPin, TokenRequired: true})
	if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q,"token":%q}`, cfg.URL, cfg.CertPin, cfg.Token)) != success {
		t.Fatal("configure WSS")
	}
	return cfg
}

func TestProbePeerStatusesWSS(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "secret-test-token"})
	cfg := statusLoopback(t, c, srv.Handler())
	t.Cleanup(srv.CloseAll)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	connect := func(id *rendezvous.Identity) *rendezvous.Client {
		cfg.Identity = id
		host, err := rendezvous.StartClient(ctx, cfg)
		loopbackCheck(t, err)
		t.Cleanup(host.Close)
		loopbackCheck(t, host.WaitConnected(ctx))
		return host
	}
	active, silent := addStatusHost(t, c), addStatusHost(t, c)
	host, silentHost := connect(active), connect(silent)
	offline, direct := addStatusHost(t, c), addStatusHost(t, c)
	profiles := rendezvous.NewProfileStore(c.store.stateDir)
	profile, err := profiles.Load()
	loopbackCheck(t, err)
	profile.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{
		direct.DeviceID: {Paths: []rendezvous.PathPriority{rendezvous.PathDirectLAN}},
	}
	loopbackCheck(t, profiles.Save(profile))
	viewer := c.store.identity
	before := c.Request(`{"command":"list_peers"}`)
	reply := make(chan string, 1)
	go func() { reply <- c.Request(probeRequest) }()
	for _, relay := range []*rendezvous.Client{host, silentHost} {
		select {
		case msg := <-relay.Incoming():
			to := active.DeviceID
			if relay == silentHost {
				to = silent.DeviceID
			}
			e := msg.Envelope
			if e.Kind != rendezvous.KindStatusReq || e.SessionID != statusSession || rendezvous.VerifyEnvelope(e, viewer.Public, viewer.DeviceID, to, time.Now()) != nil {
				t.Fatal("expected signed status request")
			}
		case <-ctx.Done():
			t.Fatal("missing status request")
		}
	}
	if got := c.Request(probeRequest); got != emptyStatuses {
		t.Fatal("second probe did not use empty cache", got)
	}
	now := time.Now()
	payload := rendezvous.HostStatusPayload{Hostname: "sensitive", LANIP: "192.168.1.2", SessionState: "ordinary-desktop", Ready: true, ControlMode: "desktop", UpdatedAt: now.Unix()}
	env, err := rendezvous.SignHostStatus(active, viewer.Public, statusSession, 1, payload, now)
	loopbackCheck(t, err)
	loopbackCheck(t, host.SendRelay(viewer.DeviceID, env))
	bad, err := rendezvous.SignHostStatus(silent, viewer.Public, statusSession, 1, payload, now)
	loopbackCheck(t, err)
	bad.Sig = "invalid"
	loopbackCheck(t, silentHost.SendRelay(viewer.DeviceID, bad))

	var raw string
	select {
	case raw = <-reply:
	case <-ctx.Done():
		t.Fatal("probe did not time out")
	}
	var result struct {
		OK       bool         `json:"ok"`
		Statuses []peerStatus `json:"statuses"`
	}
	loopbackCheck(t, json.Unmarshal([]byte(raw), &result))
	if !result.OK || len(result.Statuses) != 4 || raw != peerStatusesJSON(result.Statuses, false) || strings.Contains(raw, "sensitive") || strings.Contains(raw, "192.168.1.2") {
		t.Fatal("unexpected or unredacted reply", raw)
	}
	want := map[string]string{active.DeviceID: "ready", silent.DeviceID: "online", offline.DeviceID: "offline", direct.DeviceID: "unknown"}
	for _, row := range result.Statuses {
		if want[row.PeerID] != row.State || (row.UpdatedAt != 0) != (row.State == "ready") {
			t.Fatal("unexpected observation", row)
		}
		delete(want, row.PeerID)
	}
	if before != c.Request(`{"command":"list_peers"}`) {
		t.Fatal("status probe changed pairing data")
	}
	c.activePeer = active.DeviceID
	if got := c.Request(probeRequest); got != raw {
		t.Fatal("session must use cached results", got)
	}
	c.activePeer, c.managing = "", true
	if got := c.Request(probeRequest); got != raw {
		t.Fatal("pairing must use cached results", got)
	}
	fresh := c.statusCache
	c.statusCache.expires = time.Now().Add(-time.Second)
	if got := c.Request(probeRequest); got != emptyStatuses {
		t.Fatal("returned an expired snapshot", got)
	}
	c.statusCache = fresh
	if c.Request(revokeNetwork) != success || c.Request(probeRequest) != emptyStatuses {
		t.Fatal("status survived network change")
	}
	c.managing = false
}

func TestProbePeerStatusesSignalDown(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"recover", "presence_only", "unreachable"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			c := openStoredClient(t, t.TempDir(), newMemorySecrets())
			peer := addStatusHost(t, c)
			srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "secret-test-token"})
			server := httptest.NewUnstartedServer(srv.Handler())
			sockets := make(chan net.Conn, 3)
			server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
				if state == http.StateHijacked {
					sockets <- conn
				}
			}
			server.StartTLS()
			cfg := configureStatusServer(t, c, server)
			t.Cleanup(srv.CloseAll)
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cfg.Identity = peer
			host, err := rendezvous.StartClient(ctx, cfg)
			loopbackCheck(t, err)
			defer host.Close()
			loopbackCheck(t, host.WaitConnected(ctx))
			<-sockets // The host remains online throughout.

			done := make(chan string, 1)
			go func() { done <- c.Request(probeRequest) }()
			awaitRequest := func() {
				t.Helper()
				select {
				case msg := <-host.Incoming():
					if msg.Envelope.Kind != rendezvous.KindStatusReq || msg.From != c.store.identity.DeviceID {
						t.Fatal("expected a signed status request")
					}
				case result := <-done:
					t.Fatal("probe returned before observing the host", result)
				case <-ctx.Done():
					t.Fatal("missing status request")
				}
			}
			// Drop just the viewer socket after the online presence has
			// been observed, before the signed status can be delivered.
			awaitRequest()
			if action == "unreachable" {
				server.Close()
			}
			loopbackCheck(t, (<-sockets).Close())
			want := unknownStatusJSON(peer.DeviceID, true)
			if action != "unreachable" {
				awaitRequest() // Reconnect must renew both the watch and request.
				want = peerStatusesJSON([]peerStatus{{PeerID: peer.DeviceID, State: "online"}}, true)
			}
			if action == "recover" {
				now := time.Now()
				status := rendezvous.HostStatusPayload{SessionState: "ordinary-desktop", Ready: true, UpdatedAt: now.Unix()}
				viewer := c.store.identity
				env, err := rendezvous.SignHostStatus(peer, viewer.Public, statusSession, 1, status, now)
				loopbackCheck(t, err)
				loopbackCheck(t, host.SendRelay(viewer.DeviceID, env))
				want = peerStatusesJSON([]peerStatus{signedPeerStatus(peer.DeviceID, status)}, false)
			}
			select {
			case got := <-done:
				if got != want {
					t.Fatal("unexpected probe after disconnect", got)
				}
			case <-ctx.Done():
				t.Fatal("probe exceeded its deadline")
			}
			if action != "recover" {
				c.activePeer = peer.DeviceID
				if got := c.Request(probeRequest); got != emptyStatuses {
					t.Fatal("degraded observation survived in cache", got)
				}
			}
		})
	}
}

func TestProbePeerStatusesMissingPresence(t *testing.T) {
	t.Parallel()
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	host := addStatusHost(t, c)
	statusLoopback(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	want := unknownStatusJSON(host.DeviceID, true)
	if got := c.Request(probeRequest); got != want {
		t.Fatal("timed out probe must request backoff", got)
	}
}

func TestProbePeerStatusesDirectPolicy(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	host := addStatusHost(t, c)
	statusLoopback(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("direct-only peer opened a signaling socket")
	}))
	profiles := rendezvous.NewProfileStore(c.store.stateDir)
	profile, err := profiles.Load()
	loopbackCheck(t, err)
	profile.PeerPolicies = map[string]rendezvous.PeerConnectPolicy{
		host.DeviceID: {Paths: []rendezvous.PathPriority{rendezvous.PathDirectLAN}},
	}
	loopbackCheck(t, profiles.Save(profile))
	want := unknownStatusJSON(host.DeviceID, false)
	if got := c.Request(probeRequest); got != want {
		t.Fatal("direct-only peers must not trigger backoff", got)
	}
}

func TestProbePeerStatusesPermanentRejection(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	host := addStatusHost(t, c)
	srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: "different-token"})
	cfg := statusLoopback(t, c, srv.Handler())
	t.Cleanup(srv.CloseAll)
	want := unknownStatusJSON(host.DeviceID, false)
	if got := c.Request(probeRequest); got != want {
		t.Fatal("rejected credential must not trigger backoff", got)
	}
	pin := strings.Repeat("a", 64)
	saveLoopbackProfile(t, c.store.stateDir, rendezvous.SignalProfile{
		Mode: rendezvous.ModeSignalServer, URL: cfg.URL, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin,
	})
	if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q}`, cfg.URL, pin)) != success {
		t.Fatal("configure TLS pin")
	}
	if got := c.Request(probeRequest); got != want {
		t.Fatal("rejected certificate must not trigger backoff", got)
	}
}

func TestProbePeerStatusesCancellation(t *testing.T) {
	for _, action := range []string{"unauthorized", "forbidden", "revoke", "close"} {
		t.Run(action, func(t *testing.T) {
			c := openStoredClient(t, t.TempDir(), newMemorySecrets())
			host := addStatusHost(t, c)
			entered := make(chan struct{}, 1)
			statusLoopback(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case entered <- struct{}{}:
				default:
				}
				switch action {
				case "unauthorized":
					http.Error(w, "secret diagnostic 192.168.1.2", http.StatusUnauthorized)
				case "forbidden":
					http.Error(w, "secret diagnostic 192.168.1.2", http.StatusForbidden)
				default:
					<-r.Context().Done()
				}
			}))
			done := make(chan string, 1)
			go func() { done <- c.Request(probeRequest) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("upgrade did not start")
			}
			want := unknownStatusJSON(host.DeviceID, false)
			switch action {
			case "revoke":
				if c.Request(revokeNetwork) != success {
					t.Fatal("network revocation")
				}
			case "close":
				want = closed
				go c.Close()
			}
			select {
			case got := <-done:
				if got != want {
					t.Fatal(got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("probe did not drain promptly")
			}
		})
	}
}

func TestProbePeerStatusesHonorsNetwork(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	host := addStatusHost(t, c)
	statusLoopback(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unapproved WSS traffic")
		http.Error(w, "denied", http.StatusForbidden)
	}))
	want := unknownStatusJSON(host.DeviceID, false)
	// The approved physical interface does not authorize the loopback route.
	// Revoking it must not let the same request fall back to OS discovery.
	for _, request := range []string{nativeNetwork, revokeNetwork} {
		if c.Request(request) != success || c.Request(probeRequest) != want {
			t.Fatal("network authority was ignored")
		}
	}
}
