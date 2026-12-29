package clientcore

import (
	"errors"
	"math"
	"reflect"
	"testing"

	"landremote/internal/media"
)

func budgetTestHardware() DecodeLimits {
	return DecodeLimits{
		Verified: true, MaxWidth: 7680, MaxHeight: 4320, MaxFPS: 120, MaxAU: 8 << 20,
		MaxProfile: 110, MaxLevel: 62, MaxDPB: 32, MaxRefs: 32, MaxMemoryBytes: math.MaxUint64,
	}
}

func TestIntersectBudget(t *testing.T) {
	hw, empty := budgetTestHardware(), DecodeLimits{}
	got, err := IntersectBudget(hw, empty, empty, empty)
	if err != nil || got != media.ProductBudget() || got.MaxWidth != 3840 || got.MaxHeight != 2160 ||
		got.MaxFPS != 60 || got.MaxAU != 4<<20 || got.MaxProfile != 100 || got.MaxLevel != 52 {
		t.Fatalf("product ceiling %+v, %v", got, err)
	}
	hw.MaxWidth, hw.MaxDPB = 2560, 4
	policy := DecodeLimits{MaxHeight: 1440, MaxWidth: 3840, MaxFPS: 30, MaxMemoryBytes: 48 << 20}
	approved := DecodeLimits{MaxHeight: 1080, MaxWidth: 1920, MaxFPS: 60, MaxLevel: 42}
	legacy, err := IntersectBudget(hw, policy, approved, empty)
	want := DecodeBudget{MaxWidth: 1920, MaxHeight: 1080, MaxFPS: 30, MaxAU: 4 << 20,
		MaxLevel: 42, MaxProfile: 100, MaxDPB: 4, MaxRefs: 4, MaxMemoryBytes: 48 << 20}
	if err != nil || legacy != want {
		t.Fatalf("legacy ready expanded limits: %+v, %v", legacy, err)
	}
	negotiated := DecodeLimits{MaxWidth: 1280, MaxHeight: 720, MaxAU: 1 << 20, MaxRefs: 2}
	got, err = IntersectBudget(hw, policy, approved, negotiated)
	want.MaxWidth, want.MaxHeight, want.MaxAU, want.MaxRefs = 1280, 720, 1<<20, 2
	if err != nil || got != want {
		t.Fatalf("negotiated limits: %+v, %v", got, err)
	}
}

func TestBudgetFailsClosed(t *testing.T) {
	hw, empty := budgetTestHardware(), DecodeLimits{}
	for i := range reflect.TypeOf(hw).NumField() {
		missing := hw
		reflect.ValueOf(&missing).Elem().Field(i).SetZero()
		if b, err := IntersectBudget(missing, hw, hw, hw); !errors.Is(err, ErrBudget) || b != (DecodeBudget{}) {
			t.Errorf("missing hardware %s: %+v, %v", reflect.TypeOf(hw).Field(i).Name, b, err)
		}
	}
	for _, cap := range []DecodeLimits{{MaxWidth: 1}, {MaxHeight: 1}, {MaxProfile: 77}, {MaxLevel: 9}} {
		if _, err := IntersectBudget(hw, empty, empty, cap); !errors.Is(err, ErrBudget) {
			t.Errorf("accepted incompatible stream %+v: %v", cap, err)
		}
	}
}

func TestIntersectBudgetPortrait(t *testing.T) {
	hw := budgetTestHardware()
	hw.MaxWidth, hw.MaxHeight = 1260, 2800
	b, err := IntersectBudget(hw, DecodeLimits{}, DecodeLimits{}, DecodeLimits{})
	if err != nil || b.MaxWidth != 1260 || b.MaxHeight != 2800 {
		t.Fatalf("portrait budget %+v, %v", b, err)
	}
	for i := range 3 {
		var layers [3]DecodeLimits
		layers[i] = DecodeLimits{MaxHeight: 1850}
		b, err = IntersectBudget(hw, layers[0], layers[1], layers[2])
		if err != nil || b.MaxWidth != 1260 || b.MaxHeight != 1850 {
			t.Errorf("layer %d: %+v, %v", i, b, err)
		}
	}
}

func TestPairGenerationDowngrade(t *testing.T) {
	var history CapabilityHistory
	pair := PairGeneration{Peer: "host", PairedAt: 100, RevokedEpoch: 1}
	all := Capabilities{VideoV2: true, FrameProof: true, OrdinaryOnly: true, MobileForeground: true, TextInput: true, TextTarget: true}
	for _, caps := range []Capabilities{{}, {VideoV2: true}, all, all} {
		if err := history.Observe(pair, caps); err != nil {
			t.Fatal(err)
		}
	}
	for i := range reflect.TypeOf(all).NumField() {
		weaker := all
		reflect.ValueOf(&weaker).Elem().Field(i).SetBool(false)
		// Repeated rejection must not rewrite the strong attestation.
		for range 2 {
			if err := history.Observe(pair, weaker); !errors.Is(err, ErrDowngrade) {
				t.Errorf("lost %s without downgrade error: %v", reflect.TypeOf(all).Field(i).Name, err)
			}
		}
	}
	for _, id := range []PairGeneration{
		{Peer: "other", PairedAt: 100, RevokedEpoch: 1},
		{Peer: "host", PairedAt: 101, RevokedEpoch: 1},
		{Peer: "host", PairedAt: 100, RevokedEpoch: 2},
	} {
		if err := history.Observe(id, Capabilities{}); err != nil {
			t.Errorf("cross-generation rejection: %v", err)
		}
	}
	for _, id := range []PairGeneration{{PairedAt: 100}, {Peer: "host"}} {
		if err := history.Observe(id, all); !errors.Is(err, ErrDowngrade) {
			t.Errorf("accepted invalid pairing %+v", id)
		}
	}
}
