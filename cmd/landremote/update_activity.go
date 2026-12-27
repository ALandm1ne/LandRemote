package main

import (
	"context"
	"sync"
	"time"
)

type updateActivity uint8

const (
	activityUnknown updateActivity = iota
	activityIdle
	activityActive
	activityMaintenance
)

const updateActivityTimeout = 2500 * time.Millisecond

// A poll and a local activity notification may arrive together. Join the
// in-flight observation, but never reuse it after completion.
type updateActivityObserver struct {
	read   func(context.Context) updateActivity
	mu     sync.Mutex
	flight *updateActivityFlight
}

type updateActivityFlight struct {
	done   chan struct{}
	result updateActivity
}

func (o *updateActivityObserver) observe(parent context.Context) updateActivity {
	ctx, cancel := context.WithTimeout(parent, updateActivityTimeout)
	defer cancel()
	if ctx.Err() != nil || o.read == nil {
		return activityUnknown
	}
	o.mu.Lock()
	f := o.flight
	if f != nil {
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return activityUnknown
		case <-f.done:
			return f.result
		}
	}
	f = &updateActivityFlight{done: make(chan struct{})}
	o.flight = f
	o.mu.Unlock()
	f.result = o.read(ctx)
	if ctx.Err() != nil {
		f.result = activityUnknown
	}
	o.mu.Lock()
	o.flight = nil
	close(f.done)
	o.mu.Unlock()
	return f.result
}

var activityServiceDomain = installedServiceDomain

// The single-flight reader compares successful idle observations. A remote
// worker can accept and close a session entirely between two polls.
func (b *desktopBridge) trackUpdateActivity() func(context.Context) updateActivity {
	var previous SessionActivitySnapshot
	var idle bool
	return func(ctx context.Context) updateActivity {
		var current SessionActivitySnapshot
		state := b.observeUpdateActivity(ctx, &current)
		changed := idle && state == activityIdle && (previous.WorkerID != current.WorkerID ||
			previous.ActivityRevision != current.ActivityRevision || previous.ModelID != current.ModelID ||
			previous.ModelRevision != current.ModelRevision)
		previous, idle = current, state == activityIdle
		if changed {
			return activityUnknown
		}
		return state
	}
}

func (b *desktopBridge) readUpdateActivity(ctx context.Context) updateActivity {
	return b.observeUpdateActivity(ctx, new(SessionActivitySnapshot))
}

// This path is observation only. Even a brief exclusive probe of the
// activity lock could reject a real viewer.
func (b *desktopBridge) observeUpdateActivity(ctx context.Context, sample *SessionActivitySnapshot) updateActivity {
	if b.model == nil || ctx.Err() != nil {
		return activityUnknown
	}
	ms, a, err := b.model.maintenanceSnapshotV2(ctx)
	if err != nil || ctx.Err() != nil || b.worker != nil && a.WorkerID == "" {
		return activityUnknown
	}
	if ms.Active {
		return activityMaintenance
	}
	if ms.State != "idle" || a.ActiveSessions < 0 {
		return activityUnknown
	}
	if a.Busy || a.SessionBusy || a.ActiveSessions > 0 || a.SuperScreenActive ||
		a.InboundState != "" && a.InboundState != "idle" ||
		a.OutboundState != "" && a.OutboundState != "idle" {
		return activityActive
	}
	if b.worker == nil {
		if !singleInteractiveSession() {
			return activityUnknown
		}
		// A custom state directory can coexist with an independent service.
		// Its activity is outside this resident's observation domain.
		if _, running, err := activityServiceDomain(); err != nil || running {
			return activityUnknown
		}
	}
	*sample = a
	return activityIdle
}
