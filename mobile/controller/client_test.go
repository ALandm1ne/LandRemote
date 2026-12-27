package controller

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"landremote/internal/clientcore"
	"landremote/internal/media"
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
