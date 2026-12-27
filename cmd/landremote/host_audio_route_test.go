//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
	"landremote/internal/audio"
	"landremote/internal/rendezvous"
	"landremote/internal/winaudio"
)

const audioDuplexChild = "LANDREMOTE_TEST_AUDIO_DUPLEX_CHILD"

func init() {
	// Isolate every caller, including unrelated end-to-end viewer tests,
	// from installed LandRemote instances and parallel test binaries.
	pid := os.Getpid()
	if os.Getenv(audioDuplexChild) == "1" {
		pid = os.Getppid()
	}
	audioMutexPrefix = `Global\LandRemote-Test-` + strconv.Itoa(pid) + "-"
}

func assertNoAudioMutex(t *testing.T, suffix string) {
	t.Helper()
	// An open handle (including any leaked ERROR_ALREADY_EXISTS handle)
	// keeps the exact kernel object alive. No process-wide noise allowance.
	name, err := windows.UTF16PtrFromString(audioMutexPrefix + suffix)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if h != 0 {
		windows.CloseHandle(h)
	}
	if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		t.Fatalf("%s still reserved after teardown: %v", suffix, err)
	}
}

func audioViewerConfig(t *testing.T) PairedVideoControllerConfig {
	t.Helper()
	host, _ := rendezvous.NewEphemeralIdentity()
	viewer, _ := rendezvous.NewEphemeralIdentity()
	_, vs := pairStores(t, host, viewer)
	ep := loopEndpoint(t)
	return PairedVideoControllerConfig{
		Identity: viewer, Store: vs, PeerID: host.DeviceID, ReadOnly: true,
		AllowLoopback: true, SampleEndpoint: func(context.Context) (endpoint, error) { return ep, nil },
		AudioRender: func(context.Context, winaudio.LogFunc, func([]float32) bool) (*winaudio.RenderSink, error) {
			t.Error("render opened before Ready")
			return nil, context.Canceled
		},
	}
}

// Hold a real controller in HELLO/READY negotiation until explicitly canceled.
func awaitAudioHello(t *testing.T, cfg PairedVideoControllerConfig, want bool) func() {
	t.Helper()
	signal := newTestSignal()
	cfg.Client = signal
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- RunPairedVideoController(ctx, cfg) }()
	select {
	case err := <-done:
		cancel()
		t.Fatalf("controller stopped before Hello: %v", err)
	case msg := <-signal.out:
		e := msg.Envelope
		var hello rendezvous.VideoHello
		if e.Kind != rendezvous.KindHello || rendezvous.VerifyEnvelope(e, cfg.Identity.Public, cfg.Identity.DeviceID, cfg.PeerID, time.Now()) != nil ||
			json.Unmarshal(e.Payload, &hello) != nil || !hello.Video || hello.Audio != want {
			cancel()
			t.Fatalf("invalid signed Hello or audio=%t, want %t", hello.Audio, want)
		}
	case <-ctx.Done():
		cancel()
		t.Fatal("missing Hello")
	}
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestAudioDuplexAcrossStateDirs(t *testing.T) {
	first, second := audioViewerConfig(t), audioViewerConfig(t)
	if first.Store.path == second.Store.path {
		t.Fatal("fixture reused a state directory")
	}
	host, err := acquireHostAudioRoute()
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if next, err := acquireHostAudioRoute(); err == nil {
		next.Close()
		t.Fatal("second host acquired an occupied owner mutex")
	}
	awaitAudioHello(t, first, false)()
	host.Close()
	assertNoAudioMutex(t, audioOwnerMutex)
	assertNoAudioMutex(t, audioDuplexMutex)

	stop := awaitAudioHello(t, first, true)
	awaitAudioHello(t, second, false)()
	if next, err := acquireHostAudioRoute(); err == nil {
		next.Close()
		t.Fatal("host captured during render negotiation")
	}
	assertNoAudioMutex(t, audioOwnerMutex) // rollback after duplex rejection
	stop()
	awaitAudioHello(t, second, true)()
	assertNoAudioMutex(t, audioDuplexMutex)
}

func TestAudioDuplexAcrossProcesses(t *testing.T) {
	if os.Getenv(audioDuplexChild) == "1" {
		for _, suffix := range []string{audioOwnerMutex, audioDuplexMutex} {
			h, err := acquireAudioMutex(suffix)
			if err == nil {
				h.close()
				t.Fatalf("child acquired parent's %s", suffix)
			}
		}
		return
	}
	host, err := acquireHostAudioRoute()
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAudioDuplexAcrossProcesses$")
	cmd.Env = append(os.Environ(), audioDuplexChild+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v, %s", err, output)
	}
}

func TestAudioDuplexObjectCollision(t *testing.T) {
	name, err := windows.UTF16PtrFromString(audioMutexPrefix + audioDuplexMutex)
	if err != nil {
		t.Fatal(err)
	}
	event, err := windows.CreateEvent(nil, 0, 0, name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(event)
	if route, err := acquireHostAudioRoute(); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		route.Close()
		t.Fatalf("unexpected result for a non-mutex: %v", err)
	}
	assertNoAudioMutex(t, audioOwnerMutex)
}

func TestAudioDuplexAccessDenied(t *testing.T) {
	name, err := windows.UTF16PtrFromString(audioMutexPrefix + audioDuplexMutex)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;0x100000;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	mutex, err := windows.CreateMutexEx(&sa, name, 0, windows.READ_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(mutex)
	if route, err := acquireHostAudioRoute(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		route.Close()
		t.Fatalf("unexpected result for denied mutex: %v", err)
	}
	assertNoAudioMutex(t, audioOwnerMutex)
}

func TestAudioDuplexReconnectAndCancellation(t *testing.T) {
	cfg := audioViewerConfig(t)
	// synctest requires all controller and endpoint watcher goroutines to
	// exit. The per-name probes detect even a single residual handle.
	synctest.Test(t, func(t *testing.T) {
		var generation uint64
		for range 100 {
			host, err := acquireHostAudioRoute()
			if err != nil {
				t.Fatal(err)
			}
			if host.generation <= generation {
				host.Close()
				t.Fatal("reused route generation")
			}
			generation = host.generation
			host.Close()
			host.Close()
			assertNoAudioMutex(t, audioOwnerMutex)
			for range 10 {
				awaitAudioHello(t, cfg, true)()
				assertNoAudioMutex(t, audioDuplexMutex)
			}
		}
	})
}

func TestAudioDuplexDelayedRenderClose(t *testing.T) {
	render, err := acquireRenderAudioRoute()
	if err != nil {
		t.Fatal(err)
	}
	defer render.Close()
	worker := make(chan struct{})
	close(worker)
	sink := &delayedAudioClose{entered: make(chan struct{}), done: make(chan struct{})}
	var released <-chan struct{}
	shutdownAudioRoute(func() {}, worker, sink, func(done <-chan struct{}) { released = done }, render)
	if released == nil {
		t.Fatal("missing deferred native wait")
	}
	if other, err := acquireHostAudioRoute(); err == nil {
		other.Close()
		t.Fatal("capture opened before native render close")
	}
	close(sink.done)
	<-released
	assertNoAudioMutex(t, audioDuplexMutex)
}

// Exercise the complete grant lifetime with real kernel objects, Opus
// and Pion bindings. The two endpoints and native close are controlled.
func TestHostAudioReconnectIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTestHostAudioPolicy()
		p.route = acquireHostAudioRoute
		var watchers int
		p.watch = func(func()) (func(), error) {
			watchers++
			return func() { watchers-- }, nil
		}
		ceiling, err := p.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		scope := &sessionAudio{ceiling: ceiling}
		const media = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=mid:1\r\na=rtpmap:111 opus/48000/2\r\n"
		o := &webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: media + "a=recvonly\r\n"}
		a := &webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: media + "a=sendonly\r\n"}
		spec, ok := hostAudioOffer(o.SDP)
		if !ok {
			t.Fatal("invalid test fixture")
		}
		var previous *epochAudioSender
		for epoch := uint64(1); epoch <= 100; epoch++ {
			s := newPendingAudioSender(t.Context())
			track, err := newAudioTrack()
			if err != nil {
				t.Fatal(err)
			}
			track.expectBinding(epoch, spec)
			track.onBindingLoss(s.revoke)
			packets := make(chan struct{}, 2)
			binding := &audioTestBinding{id: "test", pt: 111, write: func() { packets <- struct{}{} }}
			if _, err := track.Bind(binding); err != nil || !track.confirmBindingSDP(o, a) {
				t.Fatal("unbound test sender", err)
			}
			ready := make(chan winaudio.CaptureHooks, 1)
			closing, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				s.runAuthorized(scope, p, epoch, track, func(ctx context.Context, cfg winaudio.CaptureConfig) (winaudio.CaptureStats, error) {
					ready <- cfg.Hooks
					<-ctx.Done()
					close(closing)
					<-finish
					return winaudio.CaptureStats{}, ctx.Err()
				}, nil, func(line string) { t.Error(line) })
			}()
			var h winaudio.CaptureHooks
			select {
			case h = <-ready:
			case <-done:
				t.Fatal("grant missing", epoch)
			}
			var pcm [audio.FrameFloats]float32
			pcm[0] = float32(epoch) / 100
			if previous != nil {
				if previous.samples(pcm[:], false) == nil || previous.gap(1) == nil || s.generation <= previous.generation ||
					s.grant.RouteGeneration <= previous.grant.RouteGeneration || s.size != 0 {
					t.Fatal("old generation survived reconnect")
				}
			}
			if h.OnSamples(pcm[:], false) != nil {
				t.Fatal("first frame denied")
			}
			<-packets
			synctest.Wait()
			if track.stamp != audio.FrameSamples || len(packets) != 0 {
				t.Fatal("RTP history crossed epochs")
			}
			if err := track.Unbind(binding); err != nil {
				t.Fatal(err)
			}
			<-closing
			if other, err := acquireRenderAudioRoute(); err == nil {
				other.Close()
				t.Fatal("render entered during native capture close")
			}
			close(finish)
			<-done
			if watchers != 0 || s.items != [4]epochAudioItem{} || s.gate.state != commitRevoked || s.gate.inFlight != 0 || scope.denied.Load() {
				t.Fatal("incomplete epoch retirement", epoch)
			}
			assertNoAudioMutex(t, audioOwnerMutex)
			assertNoAudioMutex(t, audioDuplexMutex)
			previous = s
		}
	})
}
