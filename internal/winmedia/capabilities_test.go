package winmedia

import (
	"encoding/json"
	"testing"
)

func TestHardwareCapabilitiesJSON(t *testing.T) {
	caps := HardwareCapabilities{Codecs: map[VideoCodec]CodecSupport{}, Adapters: []AdapterCapabilities{
		{LUID: 42, Outputs: []OutputCapabilities{{Primary: true, HDRCapable: true, ColorSpace: ColorSDR, BitsPerColor: 10}}},
	}}
	for _, codec := range []VideoCodec{CodecH264, CodecHEVC, CodecAV1} {
		caps.Codecs[codec] = CodecSupport{EncodeHardware: true, DecodeHardware: true, Supports10Bit: true,
			EncodeFormats: CodecFormats{NV12: true, P010: true}, DecodeFormats: CodecFormats{NV12: true, P010: true}}
	}
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	var peer HardwareCapabilities
	if err = json.Unmarshal(b, &peer); err != nil {
		t.Fatal(err)
	}
	if peer.Adapters[0].LUID != 0 {
		t.Fatal("adapter LUID leaked")
	}
}

func TestHardwareCapabilitiesStub(t *testing.T) {
	if Available {
		t.Skip("native probe has its own smoke test")
	}
	caps, err := ProbeHardwareCapabilities()
	if err == nil || len(caps.Codecs) != 0 || len(caps.Adapters) != 0 {
		t.Fatal("expected unavailable media", err)
	}
}

func TestCanonicalHardwareFormats(t *testing.T) {
	for codec, want := range map[VideoCodec]string{CodecH264: "h264", CodecHEVC: "hevc", CodecAV1: "av1", "unknown": ""} {
		if got := CanonicalCodecName(codec); got != want {
			t.Fatalf("%q => %q", codec, got)
		}
	}
	enc, dec := CodecFormats{P010: true}, CodecFormats{NV12: true, YUV444: true}
	h := HardwareCapabilities{Codecs: map[VideoCodec]CodecSupport{
		CodecHEVC: {EncodeHardware: true, DecodeHardware: true, EncodeFormats: enc, DecodeFormats: dec},
		CodecH264: {EncodeHardware: true, Supports444: true, DecodeFormats: dec},
		CodecAV1:  {DecodeHardware: true, Supports10Bit: true},
		"unknown": {EncodeHardware: true, EncodeFormats: enc},
	}}
	e, d := h.EncodeFormats(), h.DecodeFormats()
	if len(e) != 1 || len(d) != 1 || e["hevc"] != enc || d["hevc"] != dec {
		t.Fatal(e, d)
	}
	delete(e, "hevc")
	if h.EncodeFormats()["hevc"] != enc {
		t.Fatal("mutated probe results")
	}
}
