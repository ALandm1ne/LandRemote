package main

import (
	"context"
	"errors"
	"time"

	"landremote/internal/windisplay"
)

// The display worker owns s.mu. Signal after the first request completes,
// including rollback, so capture never opens on the outgoing primary.
func (s *hostDisplaySession) signalStartup(requested bool) {
	if s.startup == nil {
		return
	}
	select {
	case <-s.startup:
	default:
		s.startupRequested = requested
		close(s.startup)
	}
}

// Wait outside both locks and before publishing captureDone. Older controllers
// send no message when keeping the host settings, so bound the initial wait.
func (s *hostDisplaySession) prepareCapture(ctx context.Context) error {
	// Mobile negotiates the channel before explicit consent to change the
	// output. Even a headless host must wait for display_super_screen_set.
	if s.startup == nil || s.superScreen == nil || s.host != nil && s.host.scope.OrdinaryOnly {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.startupOpened:
		// Give a legacy controller its full reply interval even after a
		// slow SCTP open. Never hold either mutex while waiting.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.startup:
		case <-time.After(time.Second):
		}
	case <-time.After(3 * time.Second):
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.superScreen.Active() {
		return ctx.Err()
	}
	desktop, active, authorized := s.observe(s.host)
	if desktop != hostOrdinaryDesktop || !authorized {
		return nil // Preserve login, lock and revocation handling in winmedia.
	}
	hasOutput, err := s.superScreen.HasActiveOutputs()
	if err != nil || hasOutput {
		// A failed topology query does not prove the desktop is empty.
		return nil
	}
	if !active || s.startupRequested || !s.superScreen.Available() {
		return errors.New("desktop has no active output and Super Screen could not start")
	}
	status, err := s.enterSuperScreen(ctx, windisplay.SuperScreenEnterRequest{OnlyIfNoOutputs: true})
	s.logSuperMode("headless startup", 0, 0, 0, status.Snapshot.CurrentMode, err)
	if desktop, active, authorized = s.observe(s.host); active && authorized {
		s.send(displayWireMessage{Type: "display_state", State: s.state(desktop)})
	}
	return err
}

// Caller holds s.mu. Recheck the verified epoch and console after joining
// capture, as either can change while the native handles are closing.
func (s *hostDisplaySession) enterSuperScreen(parent context.Context, req windisplay.SuperScreenEnterRequest) (status windisplay.SuperScreenState, err error) {
	virtual := s.superScreen.Active()
	resume, err := s.beforeTopologyChange(false)
	if err != nil {
		return status, err
	}
	defer func() {
		resume(!virtual && !status.Active && !status.TopologyAttempted && !status.HasPendingRestore && !s.superScreen.Active())
	}()
	if err = s.checkDisplayController(); err != nil {
		return status, err
	}
	ctx, cancel := context.WithTimeout(parent, superScreenTimeout)
	defer cancel()
	return s.superScreen.Enter(ctx, req)
}

func (s *hostDisplaySession) checkDisplayController() error {
	if s.host != nil {
		current, active, authorized := s.observe(s.host)
		if !active || !authorized || current != hostOrdinaryDesktop {
			return errors.New("display control unavailable")
		}
	}
	return nil
}
