// Package displayobserve samples active Windows display paths. It has no display,
// input or power-control operations. Endpoint aliases last for one recording only.
package displayobserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

type size struct {
	Width  uint32 `json:"width"`
	Height uint32 `json:"height"`
}

type rate struct {
	Num uint32 `json:"num"`
	Den uint32 `json:"den"`
}

// Refresh rates are rational: never round 60000/1001 to 60 for comparison.
func reduced(r rate) rate {
	if r.Den == 0 {
		return r
	}
	a, b := r.Num, r.Den
	for b != 0 {
		a, b = b, a%b
	}
	return rate{r.Num / a, r.Den / a}
}

type mode struct {
	Desktop      size   `json:"desktop"`
	Left         int32  `json:"left"`
	Top          int32  `json:"top"`
	PixelFormat  uint32 `json:"pixelFormat"`
	Target       size   `json:"target"`
	Total        size   `json:"signalTotal"`
	PixelClock   uint64 `json:"pixelClockHz"`
	SignalHz     rate   `json:"signalHz"`
	PathHz       rate   `json:"pathHz"`
	Rotation     uint32 `json:"rotation"`
	Scaling      uint32 `json:"scaling"`
	Scanline     uint32 `json:"signalScanline"`
	RefreshAware bool   `json:"virtualRefreshAware"`
	Boost        bool   `json:"boostRefresh"`
}

// Raw IDs never enter the JSON record. Two adapters can use the same source/target ID.
type endpoint struct {
	adapter [2]uint32
	id      uint32
}

type rawPath struct {
	source, target endpoint
	technology     uint32
	mode           *mode
}

type path struct {
	Source     int    `json:"source"`
	Target     int    `json:"target"`
	Technology uint32 `json:"outputTechnology"`
	Mode       *mode  `json:"mode"` // null when Windows did not supply comparable modes
}

type aliases map[endpoint]int

func (a aliases) id(e endpoint) int {
	if v, ok := a[e]; ok {
		return v
	}
	v := len(a) + 1
	a[e] = v
	return v
}

type observer struct {
	sources, targets aliases
	baseline         []path
	away             bool // a definite difference was observed, not merely a gap in samples
}

type record struct {
	Version    int       `json:"version"`
	Sample     int       `json:"sample"`
	StartedAt  time.Time `json:"queryStartedAt"`
	ObservedAt time.Time `json:"observedAt"`
	ElapsedMs  int64     `json:"elapsedMs"`
	State      string    `json:"state"`
	Complete   bool      `json:"complete"`
	Paths      []path    `json:"paths,omitempty"`
	Reason     string    `json:"reason,omitempty"`
}

func (o *observer) observe(raw []rawPath, err error) record {
	r := record{Version: 1, State: "unknown"}
	if err != nil {
		r.Reason = err.Error()
		return r
	}
	if len(raw) == 0 {
		r.Reason = "no active display paths reported"
		return r
	}
	r.Complete = true
	seen := make(map[endpoint]bool, len(raw))
	for _, p := range raw {
		if seen[p.target] {
			return record{Version: 1, State: "unknown", Reason: "duplicate active target"}
		}
		seen[p.target] = true
		r.Paths = append(r.Paths, path{o.sources.id(p.source), o.targets.id(p.target), p.technology, p.mode})
		if p.mode == nil {
			r.Complete = false
			r.Reason = "active path without comparable source and target mode"
		}
	}
	// Enumeration order is not evidence of a different set of display paths.
	slices.SortFunc(r.Paths, func(a, b path) int { return a.Target - b.Target })
	if o.baseline == nil {
		if r.Complete {
			o.baseline = slices.Clone(r.Paths)
			for i, p := range o.baseline {
				m := *p.Mode // never retain driver/fixture scratch storage
				o.baseline[i].Mode = &m
			}
			r.State = "baseline"
		}
		return r
	}
	sameRoutes := slices.EqualFunc(o.baseline, r.Paths, func(a, b path) bool {
		return a.Source == b.Source && a.Target == b.Target && a.Technology == b.Technology
	})
	if !sameRoutes {
		o.away = true
		r.State = "different"
		return r
	}
	if !r.Complete {
		return r
	}
	if !slices.EqualFunc(o.baseline, r.Paths, func(a, b path) bool { return *a.Mode == *b.Mode }) {
		o.away = true
		r.State = "different"
	} else if o.away {
		o.away = false
		r.State = "back-at-baseline"
	} else {
		r.State = "matches-baseline"
	}
	return r
}

// Record writes newline-delimited JSON. The first sample must establish a baseline;
// later gaps remain visible without discarding the baseline. No sample polls for input.
func Record(ctx context.Context, out io.Writer, samples int, interval time.Duration) error {
	return recordWith(ctx, out, samples, interval, activePaths)
}

func recordWith(ctx context.Context, out io.Writer, samples int, interval time.Duration, query func() ([]rawPath, error)) error {
	if samples < 1 || samples > 3600 || interval < 100*time.Millisecond || interval > time.Minute || time.Duration(samples-1)*interval > time.Hour {
		return errors.New("display-observe: use 1..3600 samples, an interval of 100ms..1m, and a span of at most 1h")
	}
	o := observer{sources: aliases{}, targets: aliases{}}
	enc := json.NewEncoder(out)
	start := time.Now()
	var gaps int
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for i := 1; i <= samples; i++ {
		if i > 1 {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		startedAt := time.Now()
		rows, err := query()
		now := time.Now()
		r := o.observe(rows, err)
		r.Sample = i
		r.StartedAt, r.ObservedAt = startedAt.UTC(), now.UTC()
		r.ElapsedMs = now.Sub(start).Milliseconds()
		if err := enc.Encode(r); err != nil {
			return err
		}
		if !r.Complete {
			if i == 1 {
				return errors.New("display-observe: first sample cannot establish a baseline; see observation and restart before the trial")
			}
			gaps++
		}
	}
	if gaps != 0 {
		return fmt.Errorf("display-observe: %d incomplete sample(s); see observations", gaps)
	}
	return nil
}
