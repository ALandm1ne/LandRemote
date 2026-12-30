package rendezvous

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSignedVideoColorCapability(t *testing.T) {
	from, _ := NewEphemeralIdentity()
	to, _ := NewEphemeralIdentity()
	now := time.Now()
	for _, tc := range []struct {
		kind    string
		payload any
		wire    string
	}{
		{KindHello, VideoHello{VideoHelloPayload: VideoHelloPayload{Video: true, SourceLeaseV1: true}, HostUpdate: 1}, `{"video":true,"source_lease_v1":true,"host_update":1}`},
		{KindReady, VideoReady{VideoReadyPayload: VideoReadyPayload{SourceLeaseV1: true}, HostUpdate: 1}, `{"source_lease_v1":true,"host_update":1}`},
		{KindHello, VideoHello{VideoHelloPayload: VideoHelloPayload{Video: true, SourceLeaseV1: true, VideoColorEvents: 1}, HostUpdate: 1}, `{"video":true,"source_lease_v1":true,"video_color_events":1,"host_update":1}`},
		{KindReady, VideoReady{VideoReadyPayload: VideoReadyPayload{SourceLeaseV1: true, VideoColorEvents: 1}, HostUpdate: 1}, `{"source_lease_v1":true,"video_color_events":1,"host_update":1}`},
	} {
		env, err := SignEnvelope(from, to.DeviceID, tc.kind, "session", 1, 0, tc.payload, now)
		if err != nil || string(env.Payload) != tc.wire {
			t.Fatalf("%s: %s, %v", tc.kind, env.Payload, err)
		}
		if err := VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now); err != nil {
			t.Fatal(err)
		}
		env.Payload = []byte(`{"video_color_events":0}`)
		if err := VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now); !errors.Is(err, ErrBadSignature) {
			t.Fatalf("unsigned change: %v", err)
		}
	}
	for _, raw := range []string{
		`{"video_color_events":2}`, `{"video_color_events":-1}`, `{"video_color_events":null}`,
		`{"video_color_events":"1"}`, `{"VIDEO_COLOR_EVENTS":1}`, `{"video_color_events":0,"video_color_events":1}`,
	} {
		for _, kind := range []string{KindHello, KindReady} {
			env, err := SignEnvelope(from, to.DeviceID, kind, "session", 1, 0, json.RawMessage(raw), now)
			if err != nil {
				t.Fatal(err)
			}
			if VerifyEnvelope(env, from.Public, from.DeviceID, to.DeviceID, now) == nil {
				t.Fatalf("accepted %s %s", kind, raw)
			}
		}
	}
}

func TestVideoColorEventsAgreement(t *testing.T) {
	for _, tc := range []struct {
		offer, echo uint8
		ok, enabled bool
	}{
		{0, 0, true, false}, {1, 0, true, false}, {0, 1, false, false},
		{1, 1, true, true}, {2, 0, false, false}, {1, 2, false, false},
	} {
		h, r := VideoHelloPayload{VideoColorEvents: tc.offer}, VideoReadyPayload{VideoColorEvents: tc.echo}
		enabled, err := VideoColorEventsEnabled(h, r)
		if enabled != tc.enabled || (err == nil) != tc.ok {
			t.Fatalf("%+v: got %v, %v", tc, enabled, err)
		}
	}
	hdr := HDR10VideoFormat()
	hello := VideoHelloPayload{Video: true, VideoV2: &VideoHelloV2{Formats: []VideoFormat{hdr, BaselineH264VideoFormat()}}}
	ready := VideoReadyPayload{VideoV2: &VideoReadyV2{SelectionID: "sel", Format: hdr, Digest: hdr.Digest()}}
	for _, caps := range [][2]uint8{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
		hello.VideoColorEvents, ready.VideoColorEvents = caps[0], caps[1]
		ok, err := VideoColorEventsEnabled(hello, ready)
		want := caps == [2]uint8{1, 1}
		if ok != want || (err == nil) != want {
			t.Fatalf("HDR %v: %v, %v", caps, ok, err)
		}
	}
	hello.VideoV2.Formats = []VideoFormat{hdr}
	if _, err := VideoColorEventsEnabled(hello, ready); err == nil {
		t.Fatal("HDR without baseline")
	}
}

func TestVideoColorEventStrictPayloads(t *testing.T) {
	digest := BaselineH264VideoFormat().Digest()
	for _, reason := range []string{"source_hdr_disabled", "source_hdr_requires_420", "capture_precision_lost",
		"capture_target_changed", "desktop_changed", "encoder_surface_lost", "encoder_color_mismatch",
		"encoder_budget_exceeded", "display_topology_changed", "device_removed"} {
		want := VideoFormatLostPayload{"sel", digest, reason}
		raw, _ := json.Marshal(want)
		var got VideoFormatLostPayload
		if err := json.Unmarshal(raw, &got); err != nil || got != want {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	valid := `{"selection_id":"sel","digest":"` + digest + `","reason":"device_removed"}`
	for _, raw := range []string{
		`null`, `[]`, `{}`, valid + `{}`,
		strings.Replace(valid, `"sel"`, `""`, 1), strings.Replace(valid, `"sel"`, `null`, 1),
		strings.Replace(valid, `sel"`, "\xff\"", 1), strings.Replace(valid, `"sel"`, `"\ud800"`, 1),
		strings.Replace(valid, digest, "a", 1), strings.Replace(valid, digest, strings.ToUpper(digest), 1),
		strings.Replace(valid, digest, strings.Repeat("z", 64), 1),
		strings.Replace(valid, "device_removed", "unknown", 1), strings.Replace(valid, "reason", "Reason", 1),
		strings.Replace(valid, "reason", "other", 1), strings.Replace(valid, `,"reason":"device_removed"`, "", 1),
		strings.Replace(valid, "{", `{"reason":"device_removed",`, 1),
		strings.Replace(valid, "{", `{"reas\u006fn":"device_removed",`, 1),
		strings.Replace(valid, "{", `{"extra":false,`, 1),
	} {
		var p VideoFormatLostPayload
		if json.Unmarshal([]byte(raw), &p) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	var p VideoFormatLostPayload
	padded := valid + strings.Repeat(" ", 1024-len(valid))
	if p.UnmarshalJSON([]byte(padded)) != nil || p.UnmarshalJSON([]byte(padded+" ")) == nil {
		t.Fatal("payload size boundary")
	}

	sync := `{"request_nonce":"0123456789abcdef","high_water":0,"selection_id":"sel","digest":"` + digest + `","action":"keep"}`
	for _, action := range []string{"keep", "baseline", "close"} {
		var p VideoResumePayload
		if err := json.Unmarshal([]byte(strings.Replace(sync, "keep", action, 1)), &p); err != nil || p.Action != action {
			t.Fatal(action, err)
		}
	}
	for _, raw := range []string{
		strings.Replace(sync, "keep", "retry", 1), strings.Replace(sync, "0123456789abcdef", "", 1),
		strings.Replace(sync, `"high_water":0,`, "", 1), strings.Replace(sync, `:0,`, `:null,`, 1),
		strings.Replace(sync, `:0,`, `:-1,`, 1), strings.Replace(sync, `:0,`, `:18446744073709551616,`, 1),
		strings.Replace(sync, "{", `{"action":"keep",`, 1), strings.Replace(sync, "action", "Action", 1),
	} {
		var p VideoResumePayload
		if json.Unmarshal([]byte(raw), &p) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func colorSession(t *testing.T) (VideoColorBinding, *Identity, *Identity) {
	t.Helper()
	host, _ := NewEphemeralIdentity()
	controller, _ := NewEphemeralIdentity()
	hdr := HDR10VideoFormat()
	h := VideoHello{VideoHelloPayload: VideoHelloPayload{Video: true, VideoColorEvents: 1,
		VideoV2: &VideoHelloV2{Formats: []VideoFormat{hdr, BaselineH264VideoFormat()}}}, HostUpdate: 1}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return VideoColorBinding{HostPublic: host.Public, ControllerPublic: controller.Public, SessionID: "session", Epoch: 3,
		OriginalHello: raw, Guard: NewReplayGuard(), Ready: VideoReadyPayload{VideoColorEvents: 1,
			VideoV2: &VideoReadyV2{SelectionID: "sel", Format: hdr, Digest: hdr.Digest()}}}, host, controller
}

func TestSignedVideoFormatLost(t *testing.T) {
	b, host, controller := colorSession(t)
	now := time.Now()
	f := b.Ready.VideoV2
	p := VideoFormatLostPayload{f.SelectionID, f.Digest, "source_hdr_disabled"}
	sign := func(from *Identity, session string, epoch uint64, p VideoFormatLostPayload) Envelope {
		env, err := SignEnvelope(from, controller.DeviceID, KindVideoFormatLost, session, epoch, 0, p, now)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	env := sign(host, b.SessionID, b.Epoch, p)
	tampered := env
	tampered.Payload = []byte(strings.Replace(string(env.Payload), p.Reason, "device_removed", 1))
	for _, bad := range []Envelope{
		tampered, sign(controller, b.SessionID, b.Epoch, p), sign(host, "other", b.Epoch, p),
		sign(host, b.SessionID, b.Epoch-1, p), sign(host, b.SessionID, b.Epoch+1, p),
		sign(host, b.SessionID, b.Epoch, VideoFormatLostPayload{"other", p.Digest, p.Reason}),
		sign(host, b.SessionID, b.Epoch, VideoFormatLostPayload{p.SelectionID, BaselineH264VideoFormat().Digest(), p.Reason}),
	} {
		if _, err := b.VerifyFormatLost(bad, now); err == nil {
			t.Fatal("accepted foreign or invalid event")
		}
	}
	if _, err := b.VerifyFormatLost(env, now.Add(MaxClockSkew+time.Second)); !errors.Is(err, ErrClockSkew) {
		t.Fatal(err)
	}
	legacy := b
	legacy.Ready.VideoColorEvents = 0
	if _, err := legacy.VerifyFormatLost(env, now); err == nil {
		t.Fatal("unnegotiated event")
	}
	if got, err := b.VerifyFormatLost(env, now); err != nil || got != p {
		t.Fatal(got, err)
	}
	if _, err := b.VerifyFormatLost(env, now); !errors.Is(err, ErrReplayedNonce) {
		t.Fatal(err)
	}
	retry := sign(host, b.SessionID, b.Epoch, p)
	// Two routes may deliver the same retry at once.
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := b.VerifyFormatLost(retry, now)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if !(first == nil && second == ErrReplayedNonce || first == ErrReplayedNonce && second == nil) {
		t.Fatal("retry must be consumed exactly once", first, second)
	}
	b.Guard.MarkTerminal(host.DeviceID, b.SessionID, b.Epoch)
	if _, err := b.VerifyFormatLost(sign(host, b.SessionID, b.Epoch, p), now); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
}

func TestSignedVideoColorSDR444Invalidation(t *testing.T) {
	b, host, controller := colorSession(t)
	base := BaselineH264VideoFormat()
	full := base
	full.Codec, full.Profile, full.Chroma = VideoCodecHEVC, "main_444", Chroma444
	hello := VideoHelloPayload{Video: true, VideoColorEvents: 1,
		VideoV2: &VideoHelloV2{Prefer444: true, Formats: []VideoFormat{full, base}}}
	raw, err := json.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	b.OriginalHello = raw
	b.Ready.VideoV2 = &VideoReadyV2{SelectionID: "sdr444", Format: full, Digest: full.Digest()}
	lost := VideoFormatLostPayload{"sdr444", full.Digest(), "source_hdr_requires_420"}
	now := time.Now()
	env, err := SignEnvelope(host, controller.DeviceID, KindVideoFormatLost, b.SessionID, b.Epoch, 0, lost, now)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.VerifyFormatLost(env, now); err != nil || got != lost {
		t.Fatal(got, err)
	}
	if f, err := SelectVideoBaseline(*hello.VideoV2, []LocalVideoMode{{full, true}, {base, true}}, false); err != nil || f != base {
		t.Fatal("did not recover to original H.264 baseline", f, err)
	}
}

func TestVideoResumeSync(t *testing.T) {
	viewer, host, controller := colorSession(t)
	server := viewer
	server.Guard = NewReplayGuard()
	now := time.Now()
	if _, err := server.Guard.AcceptOffer(controller.DeviceID, server.SessionID, 6, "offer", now); err != nil {
		t.Fatal(err)
	}
	request := func(payload []byte, attempt uint32) Envelope {
		env, err := SignEnvelope(controller, host.DeviceID, KindHello, viewer.SessionID, 4, attempt, json.RawMessage(payload), now)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	changed := []byte(strings.Replace(string(viewer.OriginalHello), `"host_update":1`, `"host_update":0`, 1))
	if server.VerifySync(request(changed, VideoSyncAttempt), now) == nil || server.VerifySync(request(viewer.OriginalHello, 0), now) == nil {
		t.Fatal("accepted changed or ordinary Hello")
	}
	req := request(viewer.OriginalHello, VideoSyncAttempt)
	staleSession := server
	staleSession.Epoch = req.Epoch
	if staleSession.VerifySync(req, now) == nil {
		t.Fatal("sync request reused the current epoch")
	}
	if err := server.VerifySync(req, now); err != nil {
		t.Fatal(err)
	}
	if err := server.VerifySync(req, now); !errors.Is(err, ErrReplayedNonce) {
		t.Fatal(err)
	}
	high := server.Guard.CurrentEpoch(controller.DeviceID, server.SessionID)
	if high != 6 {
		t.Fatal("sync changed offer high-water", high)
	}
	f := viewer.Ready.VideoV2
	p := VideoResumePayload{req.Nonce, high, f.SelectionID, f.Digest, VideoResumeBaseline}
	reply := func(epoch uint64, payload VideoResumePayload) Envelope {
		env, err := SignEnvelope(host, controller.DeviceID, KindVideoResume, viewer.SessionID, epoch, VideoSyncAttempt, payload, now)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	if _, err := viewer.VerifyResume(req, reply(req.Epoch+1, p), now); err == nil {
		t.Fatal("wrong request epoch")
	}
	stale := p
	stale.SelectionID = "retired"
	if _, err := viewer.VerifyResume(req, reply(req.Epoch, stale), now); err == nil {
		t.Fatal("wrong selection")
	}
	env := reply(req.Epoch, p)
	forged := req
	forged.Sig = ""
	if _, err := viewer.VerifyResume(forged, env, now); !errors.Is(err, ErrBadSignature) {
		t.Fatal("unauthenticated sync request", err)
	}
	if _, err := viewer.VerifyResume(request(viewer.OriginalHello, VideoSyncAttempt), env, now); err == nil {
		t.Fatal("wrong request nonce")
	}
	got, err := viewer.VerifyResume(req, env, now)
	if err != nil || got != p {
		t.Fatal(got, err)
	}
	if _, err := viewer.VerifyResume(req, env, now); !errors.Is(err, ErrReplayedNonce) {
		t.Fatal(err)
	}
	for _, tc := range []struct{ offered, committed, want uint64 }{{4, 3, 7}, {8, 3, 9}, {8, 9, 10}} {
		if next, err := got.NextEpoch(tc.offered, tc.committed, true); err != nil || next != tc.want {
			t.Fatal(next, err)
		}
	}
	if _, err := got.NextEpoch(math.MaxUint32, 3, true); err == nil {
		t.Fatal("control epoch overflow")
	}
	got.HighWater = math.MaxUint64
	if _, err := got.NextEpoch(4, 3, false); err == nil {
		t.Fatal("epoch overflow")
	}
	got.Action = VideoResumeClose
	if _, err := got.NextEpoch(4, 3, false); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
}

func TestVideoColorControlEpochBounds(t *testing.T) {
	b, host, controller := colorSession(t)
	b.Ready.ControlMode = "desktop"
	now := time.Now()
	f := b.Ready.VideoV2
	const overflow = math.MaxUint32 + 1
	sign := func(from, to *Identity, kind string, epoch uint64, p any) Envelope {
		env, err := SignEnvelope(from, to.DeviceID, kind, b.SessionID, epoch, VideoSyncAttempt, p, now)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	proposal := sign(controller, host, KindHello, overflow, json.RawMessage(b.OriginalHello))
	if !errors.Is(b.VerifySync(proposal, now), ErrStaleEpoch) {
		t.Fatal("control proposal outside input epoch range")
	}
	req := sign(controller, host, KindHello, math.MaxUint32, json.RawMessage(b.OriginalHello))
	if err := b.VerifySync(req, now); err != nil {
		t.Fatal(err)
	}
	reply := sign(host, controller, KindVideoResume, req.Epoch,
		VideoResumePayload{req.Nonce, overflow, f.SelectionID, f.Digest, VideoResumeKeep})
	if _, err := b.VerifyResume(req, reply, now); !errors.Is(err, ErrStaleEpoch) {
		t.Fatal("control high-water outside input epoch range", err)
	}
	b.Epoch = overflow
	lost := sign(host, controller, KindVideoFormatLost, b.Epoch,
		VideoFormatLostPayload{f.SelectionID, f.Digest, "device_removed"})
	if _, err := b.VerifyFormatLost(lost, now); !errors.Is(err, ErrStaleEpoch) {
		t.Fatal("control notification outside input epoch range", err)
	}
	b.Ready.ControlMode = ""
	if _, err := b.VerifyFormatLost(lost, now); err != nil {
		t.Fatal("read-only epoch incorrectly constrained", err)
	}
}
