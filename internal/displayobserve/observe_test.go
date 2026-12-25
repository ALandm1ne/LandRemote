package displayobserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func samplePath(a, id uint32) rawPath {
	adapter := [2]uint32{a, 0}
	return rawPath{endpoint{adapter, 0}, endpoint{adapter, id}, 10, &mode{Desktop: size{1920, 1080}, Target: size{1920, 1080}, SignalHz: rate{60000, 1001}}}
}

func TestObservationDistinguishesPathsAndModes(t *testing.T) {
	base := samplePath(100, 2)
	for _, tc := range []struct {
		name   string
		mutate func(*rawPath)
	}{
		{"adapter with identical dimensions and target number", func(p *rawPath) { p.target.adapter[0]++ }},
		{"target", func(p *rawPath) { p.target.id++ }},
		{"source reassigned", func(p *rawPath) { p.source.id++ }},
		{"connector type", func(p *rawPath) { p.technology++ }},
		{"fractional rate", func(p *rawPath) { p.mode.SignalHz = rate{60, 1} }},
		{"desktop not signal", func(p *rawPath) { p.mode.Desktop.Width = 1280 }},
		{"signal not desktop", func(p *rawPath) { p.mode.Target.Width = 1280 }},
		{"arrangement", func(p *rawPath) { p.mode.Left = -1920 }},
		{"dynamic refresh", func(p *rawPath) { p.mode.Boost = true }},
		{"rotation", func(p *rawPath) { p.mode.Rotation++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := observer{sources: aliases{}, targets: aliases{}}
			orig := func() record { return o.observe([]rawPath{base}, nil) }
			if r := orig(); r.State != "baseline" || !r.Complete {
				t.Fatal(r)
			}
			changed := samplePath(100, 2)
			tc.mutate(&changed)
			if r := o.observe([]rawPath{changed}, nil); r.State != "different" {
				t.Fatal(r)
			}
			if r := o.observe(nil, errors.New("screen changed")); r.State != "unknown" || r.Complete {
				t.Fatal(r)
			}
			if r := orig(); r.State != "back-at-baseline" {
				t.Fatal(r)
			}
			if r := orig(); r.State != "matches-baseline" {
				t.Fatal(r)
			}
		})
	}
}

func TestMissingModeIsNotRecovery(t *testing.T) {
	o := observer{sources: aliases{}, targets: aliases{}}
	a, b := samplePath(3, 43951), samplePath(3, 43952) // cloned source
	want := []rawPath{a, b}
	o.observe(want, nil)
	if r := o.observe([]rawPath{b, a}, nil); r.State != "matches-baseline" || r.Paths[0].Source != r.Paths[1].Source || r.Paths[0].Target == r.Paths[1].Target {
		t.Fatal(r)
	}
	for _, bad := range [][]rawPath{nil, {a, a}} {
		if r := o.observe(bad, nil); r.State != "unknown" || r.Complete {
			t.Fatal(r)
		}
	}
	partial := a
	partial.mode = nil
	if r := o.observe([]rawPath{partial, b}, nil); r.State != "unknown" || r.Complete {
		t.Fatal(r)
	}
	if r := o.observe(want, nil); r.State != "matches-baseline" {
		t.Fatal("observation gap alone is not an excursion", r)
	}
	if r := o.observe([]rawPath{partial}, nil); r.State != "different" || r.Complete {
		t.Fatal("a removed path is a definite difference even without mode data", r)
	}
	if r := o.observe([]rawPath{partial, b}, nil); r.State != "unknown" {
		t.Fatal(r)
	}
	if r := o.observe(want, nil); r.State != "back-at-baseline" {
		t.Fatal(r)
	}
	a.mode.Left = 10
	if r := o.observe(want, nil); r.State != "different" {
		t.Fatal("baseline aliased scratch data", r)
	}
}

func TestRecordFirstSampleFailureIsTerminal(t *testing.T) {
	var b bytes.Buffer
	calls := 0
	err := recordWith(context.Background(), &b, 3, 100*time.Millisecond, func() ([]rawPath, error) { calls++; return nil, errors.New("test no access") })
	var r record
	if err == nil || calls != 1 || json.Unmarshal(b.Bytes(), &r) != nil || r.Sample != 1 || r.State != "unknown" || r.Complete || r.Reason == "" {
		t.Fatal(calls, err, b.String())
	}
}

func TestRecordKeepsEvidenceAcrossGap(t *testing.T) {
	var b bytes.Buffer
	n := 0
	err := recordWith(context.Background(), &b, 4, 100*time.Millisecond, func() ([]rawPath, error) {
		n++
		switch n {
		case 2:
			return []rawPath{samplePath(77, 72539)}, nil
		case 3:
			return nil, errors.New("test gap")
		default:
			return []rawPath{samplePath(78, 72539)}, nil
		}
	})
	if err == nil || strings.Contains(b.String(), "72539") {
		t.Fatal("missing gap error or leaked raw target", err, b.String())
	}
	dec := json.NewDecoder(&b)
	var last int64
	for i, state := range []string{"baseline", "different", "unknown", "back-at-baseline"} {
		var r record
		if err := dec.Decode(&r); err != nil || r.Version != 1 || r.Sample != i+1 || r.State != state || r.Complete == (state == "unknown") || r.StartedAt.IsZero() || r.ObservedAt.Before(r.StartedAt) || r.ElapsedMs < last {
			t.Fatal(i, state, r, err)
		}
		last = r.ElapsedMs
	}
	if err := dec.Decode(new(record)); err != io.EOF {
		t.Fatal(err)
	}
}

func TestRecordingRejectsInvalidOrCancelledRequestsBeforeSampling(t *testing.T) {
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx context.Context
		n   int
		dt  time.Duration
	}{
		{cancelCtx, 2, time.Second}, {context.Background(), 0, time.Second}, {context.Background(), 3601, time.Second}, {context.Background(), 2, time.Millisecond}, {context.Background(), 2, 2 * time.Minute}, {context.Background(), 3600, time.Minute},
	} {
		if err := recordWith(tc.ctx, io.Discard, tc.n, tc.dt, func() ([]rawPath, error) { t.Fatal("unexpected query"); return nil, nil }); err == nil {
			t.Fatal(tc)
		}
	}
}
