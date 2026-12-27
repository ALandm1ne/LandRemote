package main

import (
	"sync"
	"sync/atomic"
)

// No role, session or state directory participates in these names. Only
// the test binary substitutes its own namespace before starting any peers.
var audioMutexPrefix = `Global\LandRemote-`

const (
	audioOwnerMutex  = "HostAudioOwner-v1"
	audioDuplexMutex = "AudioDuplex-v1"
)

var audioRouteGeneration atomic.Uint64

type audioRouteMutex uintptr

// Existence of the kernel objects excludes other participants. A route is
// not authorization to capture. Its lifetime must include native teardown.
type hostAudioRoute struct {
	generation    uint64
	owner, duplex audioRouteMutex
	once          sync.Once
}

func acquireHostAudioRoute() (*hostAudioRoute, error) {
	owner, err := acquireAudioMutex(audioOwnerMutex)
	if err != nil {
		return nil, err
	}
	route, err := acquireRenderAudioRoute()
	if err != nil {
		owner.close()
		return nil, err
	}
	route.owner = owner
	return route, nil
}

func acquireRenderAudioRoute() (*hostAudioRoute, error) {
	duplex, err := acquireAudioMutex(audioDuplexMutex)
	if err != nil {
		return nil, err
	}
	return &hostAudioRoute{generation: audioRouteGeneration.Add(1), duplex: duplex}, nil
}

func (r *hostAudioRoute) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.duplex.close()
		r.owner.close()
	})
}
