//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/input"
	"landremote/internal/input/inputtest"
	"landremote/internal/inputwire"
	"landremote/internal/media"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/viewerwire"
	"landremote/internal/winmedia"
	"landremote/mobile/controller"
)

type transferTestSecrets struct{ sync.Map }

func (*transferTestSecrets) Available() bool { return true }
func (s *transferTestSecrets) Get(k string) ([]byte, error) {
	v, _ := s.Load(k)
	b, _ := v.([]byte)
	return bytes.Clone(b), nil
}
func (s *transferTestSecrets) Put(k string, v []byte) error {
	s.Store(k, bytes.Clone(v))
	return nil
}
func (s *transferTestSecrets) Delete(k string) error { s.Map.Delete(k); return nil }

// Keep rendering the synthetic bootstrap frame during file IO. This also
// proves that declining transfer in the answer leaves desktop control alive.
type transferTestView struct{ client *controller.Client }

func (*transferTestView) OnState(string)         {}
func (*transferTestView) OnError(string, string) {}
func (v *transferTestView) post(k viewerwire.Kind, body []byte) error {
	h := binary.LittleEndian.AppendUint32(nil, uint32(len(body)))
	h = binary.LittleEndian.AppendUint16(h, uint16(k))
	h = binary.LittleEndian.AppendUint16(h, 0)
	return v.client.SendViewerFrame(append(h, body...))
}
func (v *transferTestView) OnVideoConfig(raw, _ string) {
	cfg, err := viewerwire.DecodeVideoConfig([]byte(raw))
	if err == nil {
		body, _ := json.Marshal(viewerwire.ConfigAck{Epoch: cfg.Epoch, ConfigID: cfg.ConfigID, OK: true, Reason: "copied"})
		_ = v.post(viewerwire.KindConfigAck, body)
	}
}
func (v *transferTestView) OnVideoAU(packet []byte) int32 {
	au, err := viewerwire.DecodeAU2(packet)
	if err != nil {
		return 2
	}
	id := au.ID
	body, err := viewerwire.EncodePresent3(viewerwire.Present3{
		PresentationID: viewerwire.PresentationID{AUSeq: id.Seq, PresentID: id.Seq, GeometryRevision: id.Epoch, SourceRevision: id.Epoch, DisplayRevision: id.Epoch, WindowGeneration: 1, VisibilityEpoch: 1, FocusGeneration: 1},
		PresentReceipt: viewerwire.PresentReceipt{Shown: true, Active: true, Width: 16, Height: 16, Epoch: id.Epoch, Seq: id.Seq, ConfigID: id.ConfigID, ReceivedNS: au.ReceivedNS, CaptureNS: au.CaptureNS},
	})
	if err != nil || v.post(viewerwire.KindPresent3, body) != nil {
		return 2
	}
	return 0
}

func transferTestSource(ctx context.Context, _ string, _ *atomic.Bool, emit func(winmedia.Sample) error, _ winmedia.LogFunc, ctl winmedia.SourceControl) error {
	// A valid 16x16 H.264 I_PCM access unit, as in the controller loopback.
	idr := media.AppendNAL(nil, []byte{0x67, 0x64, 0, 0x34, 0xac, 0xb4, 0xf4, 0x03, 0xc5, 0x8b, 0xa8})
	idr = media.AppendNAL(idr, []byte{0x68, 0xce, 0x3c, 0x80})
	idr = media.AppendNAL(idr, []byte{0x65, 0xb8, 0x4a, 0x0d, 0})
	idr = append(idr, bytes.Repeat([]byte{128}, 384)...)
	idr = append(idr, 0x80)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for stamp := uint32(4500); ; stamp += 4500 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			ctl.Issue() // select the ordinary desktop and refresh source evidence
			if err := emit(winmedia.Sample{Data: idr, Stamp: stamp}); err != nil {
				return err
			}
		}
	}
}

type transferTestSignal struct {
	*rendezvous.Client
	t       *testing.T
	enabled bool
}

func (s *transferTestSignal) SendRelay(to string, e rendezvous.Envelope) error {
	switch e.Kind {
	case rendezvous.KindReady:
		var r rendezvous.VideoReady
		if rendezvous.DecodeVideoLeg(e.Payload, &r) != nil || !r.FileTransfer || r.FileTransferVersion != 2 || r.Clipboard || r.ClipboardLazyFiles || r.ClipboardVersion != 0 {
			s.t.Error("invalid mobile transfer Ready")
		}
	case rendezvous.KindAnswer:
		var a rendezvous.SDPPayload
		if rendezvous.DecodeVideoLeg(e.Payload, &a) != nil || a.Caps["clipboard"] || a.Caps["clipboard_v2"] || a.Caps["clipboard_lazy_files"] {
			s.t.Errorf("wrong mobile Answer caps %v", a.Caps)
		}
		for _, k := range []string{rendezvous.CapFileTransfer, rendezvous.CapFileTransferV2} {
			if on, present := a.Caps[k]; on != s.enabled || present != s.enabled {
				s.t.Errorf("unexpected %s in Answer caps %v", k, a.Caps)
			}
		}
	}
	return s.Client.SendRelay(to, e)
}

type mobileTransferLoop struct {
	t        *testing.T
	client   *controller.Client
	root     string
	prefs    *peerPreferences
	manager  atomic.Pointer[pairedTransferV2]
	stall    atomic.Bool
	blocked  chan struct{}
	released chan struct{}
	unblock  func()
}

func (p *mobileTransferLoop) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

type mobileTransferTask struct {
	ID                            string `json:"task_id"`
	Direction, Name, State, Error string
	Total                         int64  `json:"total_bytes"`
	Done                          int64  `json:"done_bytes"`
	Local                         string `json:"local_path"`
	Remote                        string `json:"remote_path"`
}

type mobileTransferReply struct {
	OK, Available bool
	Error         string
	TaskID        string `json:"task_id"`
	Tasks         []mobileTransferTask
	Entries       []struct {
		Name, Path string
		IsDir      bool `json:"is_dir"`
		Size       int64
		ModTime    string `json:"mod_time"`
	}
}

func (p *mobileTransferLoop) request(raw string) mobileTransferReply {
	p.t.Helper()
	var r mobileTransferReply
	p.must(json.Unmarshal([]byte(p.client.Request(raw)), &r))
	if !r.OK {
		p.t.Fatalf("request %s: %s", raw, r.Error)
	}
	return r
}

func newMobileTransferLoop(t *testing.T, enabled bool) *mobileTransferLoop {
	t.Helper()
	p := &mobileTransferLoop{t: t, root: t.TempDir(), blocked: make(chan struct{}), released: make(chan struct{})}
	must := p.must
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	const token = "mobile-transfer"
	url, pin, _, stop := startLocalRendezvous(t, token)
	t.Cleanup(stop)
	host, err := rendezvous.NewEphemeralIdentity()
	must(err)
	viewer, err := rendezvous.NewEphemeralIdentity()
	must(err)
	hs, vs := pairStores(t, host, viewer)
	p.prefs = preferencesFor(filepath.Dir(hs.path), viewer.DeviceID)
	must(p.prefs.set(true, enabled))
	signal, err := rendezvous.StartClient(ctx, rendezvous.ClientConfig{URL: url, CertPin: pin, Token: token, Identity: host})
	must(err)
	t.Cleanup(func() { signal.Close() })
	must(signal.WaitConnected(ctx))
	must(os.Mkdir(filepath.Join(p.root, "work"), 0700))
	backend, _, store := loopSharing(t)
	backend.legacy = false
	backend.fileProfile = func() (string, error) { return p.root, nil }
	// Save the real manager so we can swap from a profile-only root to
	// synthetic drives without accessing drives on the test machine.
	start := newTransferV2Session
	newTransferV2Session = func(s *sharingEpoch, d *webrtc.DataChannel) fileManagerSession {
		v := start(s, d).(*pairedTransferV2)
		p.manager.Store(v)
		return v
	}
	t.Cleanup(func() { newTransferV2Session = start })
	// Hold an in-flight upload at the disk worker to cancel deterministically.
	release := make(chan struct{})
	p.unblock = sync.OnceFunc(func() { close(release) })
	backend.storage = func() (transfer.FileStore, func(func() error) error, func() error, error) {
		calls := 0
		stalled := false
		return store, func(op func() error) error {
				calls++
				if calls == 10 && p.stall.CompareAndSwap(true, false) {
					stalled = true
					close(p.blocked)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return op()
			}, func() error {
				if stalled {
					close(p.released)
				}
				return nil
			}, nil
	}
	ep, policy, caps := loopEndpoint(t), tempPolicy(t), baselineVideoCaps()
	focused := make(chan struct{}, 1)
	fixture := &videoFixture{testDevice: new(inputtest.Memory), testRect: &input.Rect{Width: 16, Height: 16},
		observed: func(kind byte, err error) {
			if kind == inputwire.MsgView && err == nil {
				select {
				case focused <- struct{}{}:
				default:
				}
			}
		},
	}
	var worker sync.WaitGroup
	worker.Go(func() {
		err := RunPairedVideoHost(ctx, PairedVideoHostConfig{
			Identity: host, Store: hs, Client: &transferTestSignal{signal, t, enabled}, Sharing: backend, Policy: policy, DisableAudio: true,
			Source: "pattern", ControlMode: "desktop", Fixture: fixture, RunSource: transferTestSource, LocalEncodeCaps: &caps,
			AllowLoopback: true, NewPeer: loopbackVideoPeerFactory(), SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
			OnRejected: func(reason string) { t.Log("host rejected", reason) },
		})
		if err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { p.unblock(); cancel(); worker.Wait() })
	dir, view, secrets := t.TempDir(), new(transferTestView), new(transferTestSecrets)
	must(secrets.Put("landremote.controller.ed25519.v1", viewer.Private.Seed()))
	c, err := controller.NewClientWithSecrets(dir, secrets, view)
	must(err)
	t.Cleanup(func() { c.Close() })
	p.client = c
	view.client = c
	request := p.request
	record, err := vs.Get(host.DeviceID)
	must(err)
	peer, err := json.Marshal(record)
	must(err)
	request(fmt.Sprintf(`{"command":"upsert_peer","peer":%s}`, peer))
	request(fmt.Sprintf(`{"command":"configure_signal","url":%q,"cert_pin":%q,"token":%q}`, url, pin, token))
	profile := rendezvous.SignalProfile{ID: "loopback", Name: "Loopback", Mode: rendezvous.ModeSignalServer, URL: url, TLSPolicy: rendezvous.TLSPinnedCert, CertPinSHA256: pin, TokenRequired: true, AllowedCIDRs: []string{"127.0.0.0/8"}}
	must(rendezvous.NewProfileStore(dir).Save(rendezvous.ProfileConfig{DefaultProfileID: profile.ID, Profiles: []rendezvous.SignalProfile{profile}}))
	request(`{"command":"set_profile","profile":"loopback"}`)
	request(`{"command":"set_budget","budget":{"verified":true,"max_width":1920,"max_height":1080,"max_fps":60,"max_au":4194304,"max_profile":100,"max_level":52,"max_refs":6,"max_dpb":8,"max_memory_bytes":64000000}}`)
	request(`{"command":"set_render_caps","reliableRenderReceipt":true,"supportsReorderID":true}`)
	must(c.SetForeground(true))
	request(`{"command":"set_transfer_enabled","enabled":true}`)
	request(fmt.Sprintf(`{"command":"connect","peer":%q,"read_only":false,"control_mode":"desktop"}`, host.DeviceID))
	select {
	case <-focused:
	case <-time.After(10 * time.Second):
		t.Fatal("missing input after transfer negotiation", c.Request(`{"command":"status"}`))
	}
	return p
}

func (p *mobileTransferLoop) status() mobileTransferReply {
	return p.request(`{"command":"transfer_status"}`)
}

func (p *mobileTransferLoop) start(raw string) string {
	p.t.Helper()
	id := p.request(raw).TaskID
	if id == "" {
		p.t.Fatal("missing task_id")
	}
	return id
}

func (p *mobileTransferLoop) upload(name string) string {
	p.t.Helper()
	return p.start(fmt.Sprintf(`{"command":"transfer_upload","local_path":%q,"remote_dir":"work","conflict":"rename"}`, name))
}

func (p *mobileTransferLoop) wait(id, state string) mobileTransferTask {
	p.t.Helper()
	var result mobileTransferTask
	sharingWait(p.t, "mobile task "+state, func() bool {
		for _, v := range p.status().Tasks {
			if v.ID != id {
				continue
			}
			if v.State == "queued" || v.State == "running" {
				return false
			}
			if v.State != state || state == "completed" && (v.Done != v.Total || v.Error != "") {
				p.t.Fatalf("unexpected task %+v", v)
			}
			result = v
			return true
		}
		return false
	})
	return result
}

func (p *mobileTransferLoop) stallUpload(name string) string {
	p.t.Helper()
	p.stall.Store(true)
	id := p.upload(name)
	select {
	case <-p.blocked:
	case <-time.After(5 * time.Second):
		p.t.Fatal("upload did not reach disk barrier")
	}
	return id
}

func (p *mobileTransferLoop) releaseDisk() {
	p.t.Helper()
	p.unblock()
	select {
	case <-p.released:
	case <-time.After(5 * time.Second):
		p.t.Fatal("upload did not release the host storage context")
	}
}

func (p *mobileTransferLoop) enable(on bool) {
	p.t.Helper()
	p.must(p.prefs.set(true, on))
	sharingWait(p.t, "host transfer preference", func() bool { return p.status().Available == on })
}

func TestMobileTransferAnswerDowngrade(t *testing.T) {
	p := newMobileTransferLoop(t, false)
	if p.status().Available || p.manager.Load() != nil || strings.Contains(p.client.Request(`{"command":"transfer_list_dir"}`), `"ok":true`) {
		t.Fatal("declined transfer remained enabled")
	}
}

func TestMobileTransferLoopback(t *testing.T) {
	p := newMobileTransferLoop(t, true)
	root, local := p.root, t.TempDir()
	request, must := p.request, p.must
	sharingWait(t, "mobile transfer channel", func() bool { return p.status().Available })
	if entries := request(`{"command":"transfer_list_dir"}`).Entries; len(entries) != 1 || entries[0].Path != "work" || !entries[0].IsDir {
		t.Fatal(entries)
	}
	if raw := p.client.Request(`{"command":"transfer_list_dir","path":"private-folder"}`); strings.Contains(raw, "private-folder") || strings.Contains(raw, `"ok":true`) || strings.Contains(raw, filepath.Base(root)) {
		t.Fatal("unexpected or unredacted error for missing folder", raw)
	}
	// Exercise credit replenishment in both directions, including a short tail.
	data := bytes.Repeat([]byte{0x00, 0x7f, 0xaa, 0xff, 0x12}, 16*transfer.ChunkPayloadSize+1)
	checkFile := func(name string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(name)
		must(err)
		if !bytes.Equal(got, want) {
			t.Fatal("file contents differ", filepath.Base(name))
		}
	}
	src := filepath.Join(local, "photo.bin")
	must(os.WriteFile(src, data, 0600))
	existing := filepath.Join(root, "work", "photo.bin")
	must(os.WriteFile(existing, []byte("keep"), 0600))
	sent := p.wait(p.upload(src), "completed")
	if sent.Direction != "upload" || sent.Name == "" || sent.Local != src || sent.Remote != "work/photo (1).bin" || sent.Total != int64(len(data)) {
		t.Fatalf("bad upload status %+v", sent)
	}
	checkFile(existing, []byte("keep"))
	checkFile(filepath.Join(root, "work", "photo (1).bin"), data)
	entries := request(`{"command":"transfer_list_dir","path":"work"}`).Entries
	if len(entries) != 2 || entries[0].Name != "photo (1).bin" || entries[0].IsDir || entries[0].Path != "work/photo (1).bin" || entries[0].ModTime == "" || entries[0].Size != int64(len(data)) {
		t.Fatal(entries)
	}
	dst := filepath.Join(local, "received.bin")
	must(os.WriteFile(dst, []byte("original"), 0600))
	download := func(policy string) string {
		return p.start(fmt.Sprintf(`{"command":"transfer_download","remote_path":"work/photo (1).bin","local_path":%q,"conflict":%q}`, dst, policy))
	}
	received := p.wait(download("rename"), "completed")
	if received.Direction != "download" || received.Name == "" || received.Local != filepath.Join(local, "received (1).bin") || received.Remote != sent.Remote || received.Total != sent.Total {
		t.Fatalf("bad download status %+v", received)
	}
	checkFile(dst, []byte("original"))
	checkFile(received.Local, data)
	p.wait(download("skip"), "skipped")
	checkFile(dst, []byte("original"))
	p.wait(download("overwrite"), "completed")
	checkFile(dst, data)
	cancelSrc := filepath.Join(local, "cancel.bin")
	must(os.WriteFile(cancelSrc, data, 0600))
	id := p.stallUpload(cancelSrc)
	request(fmt.Sprintf(`{"command":"transfer_cancel","task_id":%q}`, id))
	p.releaseDisk()
	p.wait(id, "canceled")
	artifacts, err := filepath.Glob(filepath.Join(root, "work", ".landremote-*"))
	must(err)
	if len(artifacts) != 0 {
		t.Fatal("cancel retained a host checkpoint")
	}
	if _, err := os.Stat(filepath.Join(root, "work", "cancel.bin")); !os.IsNotExist(err) {
		t.Fatal("cancel published a file")
	}
	request(`{"command":"transfer_list_dir","path":"work"}`)
	p.enable(false)
	drives := transfer.DriveRoots{"C:": root, "D:": t.TempDir()}
	p.manager.Load().fileDrives.Store(&drives)
	p.enable(true)
	if list := request(`{"command":"transfer_list_dir"}`).Entries; len(list) != 2 || list[0].Name != "C:" || !list[0].IsDir || list[1].Path != "D:" {
		t.Fatal("missing drives", list)
	}
	list := request(`{"command":"transfer_list_dir","path":"C:/work"}`).Entries
	if len(list) != 2 || list[0].Path != "C:/work/photo (1).bin" {
		t.Fatal("wrong drive listing", list)
	}
}

func TestMobileTransferResumeAfterRevocation(t *testing.T) {
	p := newMobileTransferLoop(t, true)
	sharingWait(t, "mobile transfer channel", func() bool { return p.status().Available })
	data := bytes.Repeat([]byte("resume"), 1<<18)
	src := filepath.Join(t.TempDir(), "resume.bin")
	p.must(os.WriteFile(src, data, 0600))
	first := p.stallUpload(src)
	p.enable(false)
	p.releaseDisk()
	p.wait(first, "failed")
	parts, err := filepath.Glob(filepath.Join(p.root, "work", ".landremote-*.lrpart.json"))
	p.must(err)
	if len(parts) != 1 {
		t.Fatal("missing interrupted upload checkpoint")
	}
	b, err := os.ReadFile(parts[0])
	p.must(err)
	var cp transfer.CheckpointRecord
	p.must(json.Unmarshal(b, &cp))
	if cp.ReceivedBytes <= 0 || cp.ReceivedBytes >= int64(len(data)) {
		t.Fatal("invalid checkpoint offset", cp.ReceivedBytes)
	}

	// Inspect the proof from the real sender, then keep the host's original
	// handler for the validation, acceptance and actual writes.
	v := p.manager.Load()
	var resumed atomic.Bool
	v.dc.(*webrtc.DataChannel).OnMessage(func(m webrtc.DataChannelMessage) {
		if k, id, err := transfer.InspectV2(m.Data); err == nil && k == transfer.ResumeProofFrame && id == cp.TransferID {
			var proof transfer.ResumeProof
			resumed.Store(json.Unmarshal(m.Data[10:], &proof) == nil && proof.ReceivedBytes == cp.ReceivedBytes && proof.PrefixSHA256 == cp.PrefixSHA256)
		}
		v.onMessage(m)
	})
	p.enable(true)
	retry := p.upload(src)
	if retry == first {
		t.Fatal("reused a native task ID")
	}
	p.wait(retry, "completed")
	got, err := os.ReadFile(filepath.Join(p.root, "work", "resume.bin"))
	p.must(err)
	if !resumed.Load() || !bytes.Equal(got, data) {
		t.Fatal("upload did not resume the verified prefix")
	}
	if _, err := os.Stat(parts[0]); !os.IsNotExist(err) {
		t.Fatal("completed upload retained checkpoint metadata")
	}
}

func TestMobileTransferCancelDownload(t *testing.T) {
	p := newMobileTransferLoop(t, true)
	sharingWait(t, "mobile transfer channel", func() bool { return p.status().Available })
	dir := t.TempDir()
	dst := filepath.Join(dir, "keep.bin")
	p.must(os.WriteFile(dst, []byte("original"), 0600))
	data := bytes.Repeat([]byte("download"), 1<<18)
	p.must(os.WriteFile(filepath.Join(p.root, "work", "sample.bin"), data, 0600))

	// Consume the first window without granting a second. The receiver has
	// written a prefix when it sends credit, and the host cannot finish.
	v := p.manager.Load()
	written := make(chan struct{})
	mark := sync.OnceFunc(func() { close(written) })
	v.dc.(*webrtc.DataChannel).OnMessage(func(m webrtc.DataChannelMessage) {
		var c transfer.ControlV2
		if m.IsString && json.Unmarshal(m.Data, &c) == nil && c.Op == "credit" {
			mark()
			return
		}
		v.onMessage(m)
	})
	id := p.start(fmt.Sprintf(`{"command":"transfer_download","remote_path":"work/sample.bin","local_path":%q,"conflict":"overwrite"}`, dst))
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not send disk credit")
	}
	checkDestination := func(wantParts int) {
		t.Helper()
		got, err := os.ReadFile(dst)
		p.must(err)
		parts, err := filepath.Glob(filepath.Join(dir, ".landremote-*"))
		p.must(err)
		if string(got) != "original" || len(parts) != wantParts {
			t.Fatalf("download changed destination or left %d staging files, want %d", len(parts), wantParts)
		}
	}
	checkDestination(2) // .part plus its checkpoint
	p.request(fmt.Sprintf(`{"command":"transfer_cancel","task_id":%q}`, id))
	p.wait(id, "canceled")
	checkDestination(0)
	sharingWait(t, "host pull cancellation", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return len(v.hostPulls) == 0
	})
}
