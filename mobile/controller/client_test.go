package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"landremote/internal/clientcore"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/viewerwire"
)

type callbacks struct {
	state  func(string)
	config func(string, string)
	au     func([]byte) int32
}

type adapterEvents struct {
	callbacks
	dir string
}

func (e *adapterEvents) OpenControllerPorts(dir string) (clientcore.Ports, error) {
	e.dir = dir
	return clientcore.Ports{}, clientcore.ErrPorts
}

func TestAdapterFailureIsNotSilentlyIgnored(t *testing.T) {
	e := &adapterEvents{}
	c, err := NewClient("local-state", e)
	if c != nil || !errors.Is(err, clientcore.ErrPorts) || e.dir != "local-state" {
		t.Fatal("adapter failure bypassed")
	}
}

func (e *callbacks) OnState(state string) {
	if e.state != nil {
		e.state(state)
	}
}
func (e *callbacks) OnVideoConfig(config, budget string) {
	if e.config != nil {
		e.config(config, budget)
	}
}
func (e *callbacks) OnVideoAU(b []byte) int32 {
	if e.au != nil {
		return e.au(b)
	}
	return 0
}
func (e *callbacks) OnError(string, string) {}

const budgetRequest = `{"command":"set_budget","budget":{"verified":true,"max_width":1920,"max_height":1080,"max_fps":60,"max_au":4194304,"max_profile":100,"max_level":52,"max_refs":6,"max_dpb":8,"max_memory_bytes":64000000}}`
const connectRequest = `{"command":"connect","peer":"paired-host"}`

func testClient(t *testing.T, e Events) *Client {
	t.Helper()
	c, err := NewClient("local-state", e)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestClientRequests(t *testing.T) {
	var state string
	e := &callbacks{state: func(s string) { state = s }}
	for _, dir := range []string{"", " \t", "a\x00b"} {
		if _, err := NewClient(dir, e); err == nil {
			t.Fatal("accepted invalid state directory")
		}
	}
	if _, err := NewClient("local-state", nil); err == nil {
		t.Fatal("accepted nil events")
	}
	c := testClient(t, e)
	for _, raw := range []string{
		`null`, `[]`, `{}`, `{"command":null}`, `{"command":"connect"}`,
		`{"command":"status","command":"disconnect"}`, `{"command":"status","\u0063ommand":"disconnect"}`,
		`{"command":"status"}{}`, `{"command":"status","extra":false}`,
		`{"command":"send_sas"}`, `{"command":"submit_text_commit","text":"x\n"}`,
		`{"command":"submit_text_commit","text":"\ud800"}`,
		`{"command":"submit_text_commit","text":"` + "\xff" + `"}`,
		`{"command":"submit_touch_tap","x":-1,"y":0}`, `{"command":"submit_touch_tap","x":null,"y":0}`,
		`{"command":"submit_touch_tap","x":1e999,"y":0}`,
		`{"command":"set_budget","budget":{"max_width":1.5}}`,
		`{"command":"set_budget","budget":{"max_width":4294967296}}`,
		`{"command":"set_budget","budget":{"verified":true,"verified":false}}`,
		`{"command":"set_budget","budget":{"fake":true}}`,
		`{"command":"set_profile","profile":null}`, `{"command":"set_profile","profile":"a\nb"}`,
		strings.Repeat(" ", viewerwire.MaxJSON) + `{"command":"status"}`,
	} {
		if got := c.Request(raw); got != invalid {
			t.Fatalf("malformed request of %d bytes returned %q", len(raw), got)
		}
	}
	for _, raw := range []string{`{"command":"submit_text_commit","text":"你好�"}`, `{"command":"submit_touch_tap","x":0,"y":0.5}`} {
		if got := c.Request(raw); got != readOnly {
			t.Fatal(got)
		}
	}
	if got := c.Request(`{"command":"set_budget","budget":{}}`); got != `{"ok":false,"error":"unverified_budget"}` {
		t.Fatal(got)
	}
	if got := c.Request(connectRequest); got != `{"ok":false,"error":"not_ready"}` {
		t.Fatal(got)
	}
	if got := c.Request(`{"command":"set_profile","profile":"wifi"}`); got != success {
		t.Fatal(got)
	}
	var result struct {
		OK     bool
		Budget clientcore.DecodeBudget
	}
	if err := json.Unmarshal([]byte(c.Request(budgetRequest)), &result); err != nil || !result.OK || result.Budget.MaxWidth != 1920 || result.Budget.MaxRefs != 6 {
		t.Fatalf("budget: %+v %v", result, err)
	}
	if err := c.SetForeground(true); err != nil {
		t.Fatal(err)
	}
	if state != c.Request(`{"command":"status"}`) {
		t.Fatal("state callback differs from status")
	}
	var status struct {
		OK, Foreground, Verified bool
		ReadOnly                 bool `json:"read_only"`
		State, Profile           string
	}
	if err := json.Unmarshal([]byte(state), &status); err != nil || !status.OK || !status.ReadOnly || !status.Foreground || !status.Verified || status.Profile != "wifi" || status.State != "idle" {
		t.Fatal(state, err)
	}
	if got := c.Request(connectRequest); got != `{"ok":false,"error":"platform_unavailable"}` {
		t.Fatal(got)
	}
	if c.Request(`{"command":"disconnect"}`) != success || c.sink != nil {
		t.Fatal("did not release unavailable sink")
	}
}

func testSink(t *testing.T, e Events) (*Client, *videoSink, viewerwire.VideoConfig) {
	t.Helper()
	c := testClient(t, e)
	if err := c.SetForeground(true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.Request(budgetRequest), `"ok":true`) {
		t.Fatal("test budget")
	}
	s := newSink(c, c.hardware)
	c.sink = s
	cfg := viewerwire.VideoConfig{Epoch: 9007199254740999, ConfigID: 7, Codec: "h264", Profile: "high", Level: 52, Framing: "annexb", CodedW: 1920, CodedH: 1088, VisibleW: 1920, VisibleH: 1080, Chroma: "4:2:0", BitDepth: 8, Primaries: "bt709", Transfer: "bt709", Matrix: "bt709", Range: "limited", MaxAU: media.MaxAU}
	s.Reset(cfg.Epoch)
	if err := s.Configure(context.Background(), cfg, media.ProductBudget()); err != nil {
		t.Fatal(err)
	}
	return c, s, cfg
}

func frame(kind viewerwire.Kind, body string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(body)))
	b = binary.LittleEndian.AppendUint16(b, uint16(kind))
	b = binary.LittleEndian.AppendUint16(b, 0)
	return append(b, body...)
}

const ackBody = `{"epoch":"9007199254740999","configId":7,"ok":true,"reason":"copied"}`
const presentBody = `{"epoch":"9007199254740999","configId":7,"seq":"9007199254741001","shown":true,"active":true,"tagged":true,"width":1920,"height":1080,"receivedNs":"77","captureNs":"66"}`

func nextEvent(t *testing.T, s *videoSink) clientcore.ViewerEvent {
	t.Helper()
	select {
	case event := <-s.Events():
		return event
	default:
		t.Fatal("missing synchronous event")
		return clientcore.ViewerEvent{}
	}
}

func acknowledge(t *testing.T, c *Client, s *videoSink) {
	t.Helper()
	b := frame(viewerwire.KindConfigAck, ackBody)
	if err := c.SendViewerFrame(b); err != nil {
		t.Fatal(err)
	}
	clear(b)
	ev := nextEvent(t, s)
	if ev.Present != nil || ev.Ack == nil || !ev.Ack.OK || ev.Ack.Reason != "copied" {
		t.Fatal("ack missing or borrowed")
	}
}

func TestViewerFrames(t *testing.T) {
	var configJSON, budgetJSON string
	c, s, cfg := testSink(t, &callbacks{config: func(a, b string) { configJSON, budgetJSON = a, b }})
	if got, err := viewerwire.DecodeVideoConfig([]byte(configJSON)); err != nil || got != cfg {
		t.Fatalf("configuration mismatch: %+v %v", got, err)
	}
	var budget clientcore.DecodeBudget
	if json.Unmarshal([]byte(budgetJSON), &budget) != nil || budget != media.ProductBudget() {
		t.Fatal("budget mismatch")
	}
	caps, att, err := s.Capabilities(context.Background())
	if err != nil || !caps.Codecs["h264"].NV12 || caps.MaxWidth != 1920 || att.ReliableRenderReceipt {
		t.Fatal("overstated capabilities")
	}
	if c.Request(budgetRequest) != busy || c.Request(connectRequest) != busy || c.Request(`{"command":"set_profile","profile":"wifi"}`) != busy {
		t.Fatal("mutated active session")
	}
	ack, present := frame(viewerwire.KindConfigAck, ackBody), frame(viewerwire.KindPresent2, presentBody)
	invalidReserved := bytes.Clone(ack)
	invalidReserved[6] = 1
	for _, bad := range [][]byte{
		nil, ack[:7], ack[:len(ack)-1], append(bytes.Clone(ack), 0), invalidReserved,
		frame(61, ackBody), frame(viewerwire.KindVideoConfig, configJSON), present,
		frame(viewerwire.KindConfigAck, strings.Replace(ackBody, `:7`, `:8`, 1)),
		frame(viewerwire.KindConfigAck, strings.Replace(ackBody, "0999", "0998", 1)),
		frame(viewerwire.KindConfigAck, strings.Replace(ackBody, `true`, `true,"ok":true`, 1)),
	} {
		if err := c.SendViewerFrame(bad); err == nil {
			t.Fatalf("accepted malformed or stale frame %x", bad)
		}
	}
	if len(s.events) != 0 {
		t.Fatal("rejected event escaped")
	}
	acknowledge(t, c, s)
	if c.SendViewerFrame(ack) == nil {
		t.Fatal("duplicate acknowledgement")
	}
	if err := c.SendViewerFrame(present); err != nil {
		t.Fatal(err)
	}
	clear(present)
	for i := 0; i < 2; i++ {
		if i == 1 && c.Request(`{"command":"submit_present","present":`+presentBody+`}`) != success {
			t.Fatal("submit_present failed")
		}
		ev := nextEvent(t, s)
		if ev.Ack != nil || ev.Present == nil || ev.Present.Identity() != (media.AUIdentity{Epoch: cfg.Epoch, ConfigID: cfg.ConfigID, Seq: 9007199254741001}) {
			t.Fatal("bad presentation event")
		}
	}
	if c.SendViewerFrame(frame(viewerwire.KindPresent2, strings.Replace(presentBody, "0999", "0998", 1))) == nil {
		t.Fatal("stale receipt")
	}
	if err := c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)); err != nil {
		t.Fatal(err)
	}
	s.Reset(cfg.Epoch + 1)
	if len(s.events) != 0 {
		t.Fatal("pending receipt survived reset")
	}
	if c.SendViewerFrame(ack) == nil || c.SendViewerFrame(frame(viewerwire.KindPresent2, presentBody)) == nil {
		t.Fatal("old generation survived reset")
	}
}

func TestSinkRejectionAndBackpressure(t *testing.T) {
	c, s, _ := testSink(t, &callbacks{})
	b := frame(viewerwire.KindConfigAck, strings.Replace(ackBody, "true", "false", 1))
	if err := c.SendViewerFrame(b); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, s); ev.Ack == nil || ev.Ack.OK || c.SendViewerFrame(frame(viewerwire.KindConfigAck, ackBody)) == nil {
		t.Fatal("negative ACK did not stop sink")
	}
	c, s, _ = testSink(t, &callbacks{})
	acknowledge(t, c, s)
	b = frame(viewerwire.KindPresent2, presentBody)
	for range cap(s.events) {
		if err := c.SendViewerFrame(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SendViewerFrame(b); !errors.Is(err, clientcore.ErrOverloaded) {
		t.Fatal(err)
	}
	nextEvent(t, s)
	if err := c.SendViewerFrame(b); err != nil {
		t.Fatal(err)
	}
	if err := c.SetForeground(false); err != nil {
		t.Fatal(err)
	}
	if c.SendViewerFrame(b) == nil {
		t.Fatal("accepted frame after background")
	}
}

type memorySecrets struct {
	mu      sync.Mutex
	items   map[string][]byte
	locked  bool
	readErr error
	writes  int
}

func newMemorySecrets() *memorySecrets {
	return &memorySecrets{items: make(map[string][]byte)}
}

func (s *memorySecrets) Available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.locked
}

func (s *memorySecrets) Get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked {
		return nil, errStoreLocked
	}
	return bytes.Clone(s.items[key]), s.readErr
}

func (s *memorySecrets) Put(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked {
		return errStoreLocked
	}
	s.items[key] = bytes.Clone(value)
	s.writes++
	return nil
}

func (s *memorySecrets) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked {
		return errStoreLocked
	}
	delete(s.items, key)
	return nil
}

func openStoredClient(t *testing.T, dir string, secrets SecretStore) *Client {
	t.Helper()
	c, err := NewClientWithSecrets(dir, secrets, &callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestMobileControllerLockedSecretStoreNeverCreatesDuplicateIdentity(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	reject := func(store SecretStore, want error) {
		t.Helper()
		writes := secrets.writes
		c, err := NewClientWithSecrets(dir, store, &callbacks{})
		if c != nil || !errors.Is(err, want) || secrets.writes != writes {
			t.Fatalf("unexpected provisioning result: %v", err)
		}
	}
	reject(nil, errSecretUnavailable)
	secrets.locked = true
	reject(secrets, errStoreLocked)
	secrets.locked = false
	secrets.readErr = errors.New("sensitive native diagnostic")
	reject(secrets, errStoreLocked)
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("locked store created a file", err)
	}
	secrets.readErr = nil
	c := openStoredClient(t, dir, secrets)
	listing := c.Request(`{"command":"list_peers"}`)
	seed := secrets.items[identityKey]
	if len(seed) != 32 || secrets.writes != 1 || !strings.Contains(listing, `"peers":[]`) {
		t.Fatal("expected one protected Ed25519 identity")
	}
	secrets.locked = true
	if c.Request(`{"command":"list_peers"}`) != `{"ok":false,"error":"store_locked"}` {
		t.Fatal("native store locked after initialization")
	}
	c.Close()
	reject(secrets, errStoreLocked)
	secrets.locked = false
	for _, invalid := range [][]byte{nil, {1}, bytes.Repeat([]byte{77}, 32)} {
		secrets.items[identityKey] = invalid
		reject(secrets, errStoreLocked)
	}
	secrets.items[identityKey] = seed
	if openStoredClient(t, dir, secrets).Request(`{"command":"list_peers"}`) != listing || secrets.writes != 1 {
		t.Fatal("identity changed after unlock")
	}
}

func TestMobileControllerRevokedPeerRejected(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	host, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		t.Fatal(err)
	}
	rec := rendezvous.PeerRecord{DeviceID: host.DeviceID, PubKey: base64.StdEncoding.EncodeToString(host.Public),
		Role: rendezvous.RoleHost, PairedAt: 123, Revoked: new(bool)}
	upsert := func(r rendezvous.PeerRecord) string {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return c.Request(fmt.Sprintf(`{"command":"upsert_peer","peer":%s}`, raw))
	}
	pinned := func() rendezvous.PeerRecord {
		t.Helper()
		var got struct {
			Peers []rendezvous.PeerRecord
		}
		if json.Unmarshal([]byte(c.Request(`{"command":"list_peers"}`)), &got) != nil || len(got.Peers) != 1 {
			t.Fatal("missing pinned host")
		}
		return got.Peers[0]
	}
	for _, field := range []func(*rendezvous.PeerRecord){
		func(r *rendezvous.PeerRecord) { r.Revoked = nil },
		func(r *rendezvous.PeerRecord) { r.Role = rendezvous.RoleController },
		func(r *rendezvous.PeerRecord) { r.DeviceID = strings.Repeat("0", 64) },
		func(r *rendezvous.PeerRecord) { r.LastLANIP = "not an IP address" },
	} {
		bad := rec
		field(&bad)
		if upsert(bad) != invalid {
			t.Fatal("accepted invalid peer")
		}
	}
	if upsert(rec) != success {
		t.Fatal("initial host registration failed")
	}
	original := pinned()
	if upsert(original) != success || pinned().RevokedEpoch <= original.RevokedEpoch {
		t.Fatal("host update did not advance the epoch")
	}
	const refused = `{"ok":false,"error":"peer_revoked"}`
	if upsert(original) != refused {
		t.Fatal("accepted a stale pairing generation")
	}
	atRevoke := pinned()
	revoke := fmt.Sprintf(`{"command":"revoke_peer","peer_id":%q}`, host.DeviceID)
	if c.Request(revoke) != success || !pinned().IsRevoked() || pinned().RevokedEpoch <= atRevoke.RevokedEpoch {
		t.Fatal("revoke failed to advance the epoch")
	}
	revoked := pinned()
	for range 2 {
		if c.SetForeground(true) != nil || !strings.Contains(c.Request(budgetRequest), `"ok":true`) {
			t.Fatal("client not ready")
		}
		if upsert(atRevoke) != refused || c.Request(fmt.Sprintf(`{"command":"connect","peer":%q}`, host.DeviceID)) != refused {
			t.Fatal("old credentials restored a revoked host")
		}
		c.Close()
		c = openStoredClient(t, dir, secrets)
	}
	if c.store.pairPeer(rec, "001234") != nil || pinned().IsRevoked() || pinned().RevokedEpoch <= revoked.RevokedEpoch ||
		upsert(atRevoke) != refused || c.store.UpdateHint(atRevoke, "192.168.1.2") == nil {
		t.Fatal("re-pair did not fence off old credentials")
	}
	c.Close()
	if err := os.WriteFile(filepath.Join(dir, peerFile), []byte(`{"version":1,"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if client, err := NewClientWithSecrets(dir, secrets, &callbacks{}); client != nil || !errors.Is(err, rendezvous.ErrStoreCorrupt) {
		t.Fatal("corrupt peer store accepted or reset")
	}
}

func TestMobileSignalConfigurationBindsTokenToDestination(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	for _, request := range []string{
		`{"command":"configure_signal","url":"ws://host"}`,
		`{"command":"configure_signal","url":"wss://user:password@host"}`,
		`{"command":"configure_signal","url":"wss://host/?token=secret"}`,
		`{"command":"configure_signal","url":"wss://host","cert_pin":"bad"}`,
		`{"command":"configure_signal","url":"wss://host","token":null}`,
		`{"command":"configure_signal","url":"tcp://host:9","token":"x"}`,
		`{"command":"list_peers","extra":true}`,
		`{"command":"upsert_peer","peer":{"device_id":"host","private_key":"key"}}`,
		`{"command":"revoke_peer","peer_id":"deadbeef"}`,
		`{"command":"pair","code":null}`,
	} {
		if c.Request(request) != invalid {
			t.Fatal("malformed management command accepted")
		}
	}
	const token = "fixture-private-enrollment"
	if c.Request(`{"command":"configure_signal","url":"wss://host/ws","token":"`+token+`"}`) != success {
		t.Fatal("failed to configure system CA endpoint")
	}
	c.Close()
	c = openStoredClient(t, dir, secrets)
	cfg, got, err := c.store.signalConfig()
	if err != nil || cfg.URL != "wss://host/ws" || cfg.TokenRef == "" || got != token {
		t.Fatal("protected signal config not restored")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatal("unexpected controller state files", err)
	}
	seed := secrets.items[identityKey]
	checkPublic := func(raw []byte) {
		t.Helper()
		if bytes.Contains(raw, seed) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(seed))) ||
			bytes.Contains(raw, []byte(token)) {
			t.Fatal("secret exposed in public data")
		}
	}
	checkPublic([]byte(c.Request(`{"command":"list_peers"}`)))
	if info, err := os.Stat(dir); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatal("state directory permissions")
	}
	for _, file := range files {
		if info, err := file.Info(); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("state file permissions")
		}
		raw, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		checkPublic(raw)
		if file.Name() == signalFile {
			if bytes.Contains(raw, []byte("token_file")) {
				t.Fatal("desktop token file reference persisted")
			}
			raw = bytes.ReplaceAll(raw, []byte("wss://host"), []byte("wss://changed"))
			if err := os.WriteFile(filepath.Join(dir, signalFile), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, got, err := c.store.signalConfig(); err == nil || got != "" {
		t.Fatal("old token forwarded after endpoint changed")
	}
}

func TestMobileSignalRouteAndRotation(t *testing.T) {
	dir, secrets := t.TempDir(), newMemorySecrets()
	c := openStoredClient(t, dir, secrets)
	peer := strings.Repeat("a", 64)
	if c.Request(`{"command":"configure_signal","url":"wss://first.example/ws","token":"original"}`) != success {
		t.Fatal("first configuration")
	}
	first, err := c.store.route("", peer)
	if err != nil || first.server.Token != "original" {
		t.Fatal("missing first route")
	}
	if c.Request(`{"command":"configure_signal","url":"wss://second.example/ws","token":"rotated"}`) != success {
		t.Fatal("change endpoint")
	}
	second, err := c.store.route("", peer)
	if err != nil || first.server.URL == second.server.URL || second.server.Token != "rotated" || len(secrets.items) != 2 {
		t.Fatal("rotation did not retire the old credential")
	}
	home := rendezvous.SignalProfile{ID: "home", Name: "Home", Mode: rendezvous.ModeSignalServer,
		URL: second.server.URL, TLSPolicy: rendezvous.TLSSystemCA, TokenRequired: true, AllowedInterfaces: []string{"wlan*"}}
	other := home
	other.ID, other.URL = "other", first.server.URL
	bundle := rendezvous.ProfileConfig{DefaultProfileID: other.ID, Profiles: []rendezvous.SignalProfile{home, other},
		PeerPolicies: map[string]rendezvous.PeerConnectPolicy{peer: {BoundProfileID: home.ID}}}
	if err := rendezvous.NewProfileStore(dir).Save(bundle); err != nil {
		t.Fatal(err)
	}
	selected, err := c.store.route("", peer)
	if err != nil || selected.profile.ID != home.ID || selected.server.Token != "rotated" {
		t.Fatal("lost explicit peer policy")
	}
	if _, err := c.store.route(other.ID, peer); !errors.Is(err, rendezvous.ErrNoSignalProfile) {
		t.Fatal("bypassed peer binding")
	}
	if _, err := c.store.route("unknown", ""); !errors.Is(err, rendezvous.ErrNoSignalProfile) {
		t.Fatal("unknown profile fell back to default")
	}
	if _, err := c.store.route(other.ID, ""); !errors.Is(err, errStoreLocked) {
		t.Fatal("unrelated profile inherited a token")
	}
}

func TestPairFailureCodes(t *testing.T) {
	private := errors.New("wss://example.invalid/?token=secret C:\\private")
	for _, tc := range []struct {
		err  error
		code string
	}{
		{&rendezvous.TransportError{Class: rendezvous.FailureCredential, Err: private}, "pair_auth_failed"},
		{&rendezvous.TransportError{Class: rendezvous.FailureSecurity, Err: private}, "pair_tls_failed"},
		{context.DeadlineExceeded, "pair_timeout"},
		{&rendezvous.TransportError{Class: rendezvous.FailureNetwork, Err: private}, "pair_timeout"},
		{fmt.Errorf("dial: %w", rendezvous.ErrEgressDenied), "pair_network_denied"},
		{rendezvous.ErrEgressUnverified, "pair_network_denied"},
		{context.Canceled, "pair_network_denied"},
		{errPairRejected, "pair_code_invalid"},
		{errors.New("pair failed: pair_slot_not_found"), "pair_code_invalid"},
		{errors.New("pair failed: pair_slot_not_found secret"), "pair_failed"},
		{rendezvous.ErrBadSignature, "pair_failed"},
		{errStoreLocked, "store_locked"},
		{private, "pair_failed"},
	} {
		if pairFailure(tc.err) != fmt.Sprintf(`{"ok":false,"error":%q}`, tc.code) {
			t.Errorf("expected sanitized %s", tc.code)
		}
	}
}

func TestPairSignalingDiagnostics(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	if c.Request(`{"command":"pair","code":"invalid"}`) != pairCodeInvalid {
		t.Fatal("invalid local code")
	}
	code, err := rendezvous.GeneratePairCode()
	loopbackCheck(t, err)
	request := fmt.Sprintf(`{"command":"pair","code":%q}`, code)
	const auth = `{"ok":false,"error":"pair_auth_failed"}`
	const token = "private-test-token"
	srv := rendezvous.NewServer(rendezvous.ServerConfig{EnrollmentToken: token})
	var status atomic.Int32
	entered := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := status.Load(); code == -1 {
			close(entered)
			<-r.Context().Done()
			return
		} else if code != 0 {
			http.Error(w, token, int(code))
			return
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	defer srv.CloseAll()
	url := "wss://" + server.Listener.Addr().String() + "/v1/ws"
	pin := rendezvous.CertFingerprint(server.Certificate())
	profile := rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer, URL: url,
		TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin}
	for _, tc := range []struct {
		status      int32
		required    bool
		token, want string
	}{
		{0, true, "", auth},
		{http.StatusUnauthorized, false, "", auth},
		{http.StatusForbidden, false, "rejected", auth},
		{http.StatusServiceUnavailable, false, "", `{"ok":false,"error":"pair_timeout"}`},
		{0, false, "rejected", auth},
		{0, true, token, pairCodeInvalid},
	} {
		status.Store(tc.status)
		profile.TokenRequired = tc.required
		saveLoopbackProfile(t, c.store.stateDir, profile)
		if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q,"token":%q}`, url, pin, tc.token)) != success {
			t.Fatal("configure signal")
		}
		if got := c.Request(request); got != tc.want {
			t.Errorf("expected %s", tc.want)
		}
	}
	// Withdraw the network while the server is holding the upgrade open.
	status.Store(-1)
	done := make(chan string, 1)
	go func() { done <- c.Request(request) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("upgrade did not start")
	}
	if c.Request(revokeNetwork) != success {
		t.Fatal("network revocation")
	}
	select {
	case reply := <-done:
		if reply != pairNetworkDenied {
			t.Fatal("lost network during pairing")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not interrupt pairing")
	}
	if c.Request(request) != pairNetworkDenied {
		t.Fatal("revoked network")
	}
}

func TestPairDirectHostRejectsWrongCode(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	id, err := rendezvous.NewEphemeralIdentity()
	loopbackCheck(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	listening := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := rendezvous.RunDirectPairHost(ctx, rendezvous.DirectPairHostConfig{
			Identity: id, ListenAddr: "127.0.0.1:0", Code: "AAAA-AAAA-AAAA-AAAA",
			OnListening: func(addr net.Addr, _ string) { listening <- addr.String() },
		})
		done <- err
	}()
	select {
	case addr := <-listening:
		reply := c.Request(fmt.Sprintf(`{"command":"pair","code":"BBBB-BBBB-BBBB-BBBB","host_hint":%q}`, addr))
		cancel()
		<-done
		if reply != pairCodeInvalid {
			t.Fatal("expected rejected direct pairing code")
		}
	case err := <-done:
		t.Fatal("listener stopped", err)
	}
}

func TestMobilePairRejectsWrongCertificateBeforeUpgrade(t *testing.T) {
	c := openStoredClient(t, t.TempDir(), newMemorySecrets())
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("untrusted endpoint received WebSocket request")
	}))
	defer server.Close()
	address := "wss://" + server.Listener.Addr().String() + "/v1/ws"
	saveLoopbackProfile(t, c.store.stateDir, rendezvous.SignalProfile{Mode: rendezvous.ModeSignalServer,
		URL: address, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: strings.Repeat("a", 64)})
	if c.Request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q}`, address, strings.Repeat("a", 64))) != success {
		t.Fatal("invalid fixture")
	}
	code, err := rendezvous.GeneratePairCode()
	if err != nil {
		t.Fatal(err)
	}
	if c.Request(fmt.Sprintf(`{"command":"pair","code":%q}`, code)) != `{"ok":false,"error":"pair_tls_failed"}` {
		t.Fatal("expected a sanitized pairing failure")
	}
	if peers, err := c.store.List(); err != nil || len(peers) != 0 {
		t.Fatal("failed pairing changed trust")
	}
}
