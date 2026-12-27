package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"landremote/internal/prefs"
)

type peerFeatures struct {
	Clipboard bool `json:"clipboardSync"`
	Files     bool `json:"fileTransfer"`
}

var defaultFeatures = peerFeatures{true, true}

// Sessions for one peer in the resident share the same
// notification source, including the host serving an inbound connection.
type peerPreferences struct {
	peerPrefsKey
	mu      sync.Mutex // serializes disk access and publication
	current atomic.Pointer[preferenceSnapshot]
}
type preferenceSnapshot struct {
	features               peerFeatures
	revision, fileRevision uint64
	changed                chan struct{}
}

var preferencesByPath sync.Map

func preferencesFor(dir, id string) *peerPreferences {
	key, err := peerPrefsFor(dir, id)
	if err != nil {
		p := new(peerPreferences)
		p.current.Store(&preferenceSnapshot{changed: make(chan struct{})})
		return p
	}
	if v, ok := preferencesByPath.Load(key); ok {
		return v.(*peerPreferences)
	}
	p := &peerPreferences{peerPrefsKey: key}
	features, _ := p.read()
	p.current.Store(&preferenceSnapshot{features: features, changed: make(chan struct{})})
	v, _ := preferencesByPath.LoadOrStore(key, p)
	return v.(*peerPreferences)
}

func (p *peerPreferences) read() (peerFeatures, error) {
	c, err := p.readPrefs("transfer")
	if err != nil {
		return peerFeatures{}, err
	}
	t := c.ForPeer(p.id).Transfer
	return peerFeatures{Clipboard: t.ClipboardSync, Files: t.FileDropEnabled}, nil
}
func (p *peerPreferences) snapshot() (peerFeatures, uint64, <-chan struct{}) {
	v := p.current.Load()
	return v.features, v.revision, v.changed
}
func (p *peerPreferences) publish(v peerFeatures) {
	old := p.current.Load()
	if v == old.features {
		return
	}
	next := *old
	next.features = v
	next.revision++
	if v.Files != old.features.Files {
		next.fileRevision++
	}
	next.changed = make(chan struct{})
	p.current.Store(&next)
	close(old.changed)
}
func (p *peerPreferences) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, _ := p.read()
	p.publish(v)
}
func (p *peerPreferences) set(files, on bool) error {
	return p.setIf(files, on, nil)
}

func (p *peerPreferences) setIf(files, on bool, allowed func() bool) error {
	if allowed == nil {
		p.mu.Lock()
	} else {
		for !p.mu.TryLock() {
			if !allowed() {
				return context.Canceled
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	defer p.mu.Unlock()
	if allowed != nil && !allowed() {
		return context.Canceled
	}
	var v peerFeatures
	err := p.updatePrefs("transfer", allowed, func(o *prefs.PeerOverride, current prefs.Prefs) error {
		v = peerFeatures{Clipboard: current.Transfer.ClipboardSync, Files: current.Transfer.FileDropEnabled}
		if files {
			v.Files = on
			return prefs.Set(on).Apply(&o.Transfer.FileDropEnabled)
		}
		v.Clipboard = on
		return prefs.Set(on).Apply(&o.Transfer.ClipboardSync)
	})
	if err == nil {
		p.publish(v)
	}
	return err
}
