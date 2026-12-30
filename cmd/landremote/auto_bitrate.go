package main

import (
	"fmt"
	"time"

	"github.com/pion/rtcp"

	"landremote/internal/netadapt"
	"landremote/internal/winmedia"
)

// Capture can outlive a WebRTC epoch. The embedded controller owns all
// synchronized state, including the sender's transport sequence history.
type autoBitrateController struct {
	netadapt.Controller
	now  func() time.Time
	logf func(string, ...any)
}

func (c *autoBitrateController) logChange(change netadapt.CapChange) {
	if c.logf == nil || change.Before == change.After {
		return
	}
	format := func(bps uint32) string {
		if bps%winmedia.Mbps != 0 {
			return fmt.Sprintf("%d kbps", bps/1000)
		}
		return winmedia.FormatBitrate(bps)
	}
	c.logf("auto bitrate cap: %s -> %s (base %.1f Mbps)",
		format(change.Before), format(change.After), float64(change.BaseBps)/winmedia.Mbps)
}

func (c *autoBitrateController) ResetEpoch(now time.Time, videoSSRC uint32) {
	c.logChange(c.Controller.ResetEpoch(now, videoSSRC))
}

func (c *autoBitrateController) SetManual(manual bool) {
	c.logChange(c.Controller.SetManual(c.now(), manual))
}

func (c *autoBitrateController) OnMediaStatus(s winmedia.ActiveMediaStatus) {
	m := netadapt.Mode{Width: s.Width, Height: s.Height, FPS: s.EffectiveFPS}
	if m.Width >= 2 && m.Height >= 2 && m.FPS > 0 {
		m.BaseBps = winmedia.TargetBitrate(m.Width, m.Height, m.FPS)
		m.LegacyFloorBps = winmedia.AutoBitrateFloor(m.BaseBps)
	}
	c.logChange(c.Controller.SetMode(c.now(), m, s.BitrateBps))
}

func (c *autoBitrateController) OnRTCP(now time.Time, packet rtcp.Packet) {
	c.logChange(c.Controller.OnRTCP(now, packet))
}

func (c *autoBitrateController) Telemetry() netadapt.Telemetry {
	return c.Controller.TelemetryAt(c.now())
}
