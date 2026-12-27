package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"strconv"
	"sync"
	"time"

	"landremote/internal/manageipc"
)

const (
	audioStatusOp        = "host-audio-status"
	audioApplyOp         = "host-audio-apply"
	audioStopOp          = "host-audio-stop"
	audioSaveUnconfirmed = "已阻断，保存未确认"
)

type hostAudioRequest struct {
	Version            int    `json:"v"`
	Op                 string `json:"op"`
	RequestID          string `json:"requestID"`
	ExpectedGeneration string `json:"expectedGeneration"`
	Intent             string `json:"intent"`
	Consent            int    `json:"crossDeviceConsentVersion"`
	WorkerInstance     string `json:"workerInstance,omitempty"`
}

type hostAudioStatus struct {
	Capable          bool   `json:"capable"`
	Generation       string `json:"generation"`
	WorkerInstance   string `json:"workerInstance"`
	Configured       string `json:"configured"`
	Active           string `json:"active"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	ProcessAvailable bool   `json:"processAvailable"`
	CanElevate       bool   `json:"canElevate"`
	Saved            bool   `json:"saved"`
	Applied          bool   `json:"applied"`
	Revoked          bool   `json:"revoked"`
}

func unavailableAudio() hostAudioStatus {
	return hostAudioStatus{Generation: "0", Configured: "off", Active: "none", State: "unconfirmed", Reason: "主机版本不支持或无法确认声音共享状态"}
}

func audioGeneration(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil && strconv.FormatUint(n, 10) == s
}

func (q hostAudioRequest) valid() bool {
	if _, ok := audioGeneration(q.ExpectedGeneration); !ok || q.Version != 1 || !manageipc.ValidID(q.RequestID) {
		return false
	}
	switch q.Op {
	case audioStatusOp:
		return q.Intent == "query" && q.Consent == 0 && q.WorkerInstance == "" && q.ExpectedGeneration == "0"
	case audioStopOp:
		return q.Intent == "off" && q.Consent == 0 && q.WorkerInstance == ""
	case audioApplyOp:
		return manageipc.ValidID(q.WorkerInstance) && (q.Intent == "endpoint" && q.Consent == 0 || q.Intent == "process" && q.Consent == 1)
	}
	return false
}

func decodeHostAudioRequest(data []byte) (hostAudioRequest, error) {
	var q hostAudioRequest
	var fields map[string]jsontext.Value
	if len(data) > 1024 || json.Unmarshal(data, &fields) != nil ||
		json.Unmarshal(data, &q, json.RejectUnknownMembers(true)) != nil || !q.valid() {
		return hostAudioRequest{}, manageipc.ErrInvalidFrame
	}
	count := 6
	if q.Op == audioApplyOp {
		count++
	}
	if len(fields) != count || (fields["workerInstance"] != nil) != (q.Op == audioApplyOp) {
		return hostAudioRequest{}, manageipc.ErrInvalidFrame
	}
	for _, v := range fields {
		if v.Kind() == 'n' {
			return hostAudioRequest{}, manageipc.ErrInvalidFrame
		}
	}
	return q, nil
}

type audioControlReply struct {
	Version   int             `json:"v"`
	OK        bool            `json:"ok"`
	Code      string          `json:"code"`
	RequestID string          `json:"requestID"`
	Audio     hostAudioStatus `json:"hostAudio"`
}

// A one-shot inherited stdio exchange. Requiring EOF excludes a second JSON
// command. No resident, update poll, device discovery or policy path here.
func hostAudioControl(ctx context.Context, in io.Reader, out io.Writer, call func(context.Context, hostAudioRequest) (hostAudioStatus, error)) error {
	body, err := io.ReadAll(io.LimitReader(in, 1025))
	if err != nil {
		return manageipc.ErrInvalidFrame
	}
	q, err := decodeHostAudioRequest(body)
	reply := audioControlReply{Version: 1, RequestID: q.RequestID, Code: "invalid-request", Audio: unavailableAudio()}
	if err == nil {
		budget := 2500 * time.Millisecond
		if q.Op == audioStatusOp {
			budget = time.Second
		} else if q.Op == audioApplyOp {
			budget = 58 * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		reply.Audio, err = call(ctx, q)
		switch {
		case err == nil:
			reply.OK, reply.Code = true, "ok"
		case errors.Is(err, manageipc.ErrConflict):
			reply.Code = "stale-generation"
		case errors.Is(err, manageipc.ErrPending):
			reply.Code = "pending"
		case reply.Audio.Reason == audioSaveUnconfirmed:
			reply.Code = "storage-failed"
		case errors.Is(err, manageipc.ErrAccessDenied):
			reply.Code = "access-denied"
		case errors.Is(err, manageipc.ErrBusy):
			reply.Code = "busy"
		default:
			reply.Code = "unconfirmed"
		}
	}
	data, err := json.Marshal(reply)
	if err != nil || len(data) >= 4096 {
		return manageipc.ErrInvalidFrame
	}
	_, err = out.Write(append(data, '\n'))
	return err
}

type audioPolicyStore interface {
	read(string) (hostAudioPolicyRecord, bool, error)
	write(string, string, hostAudioPolicyRecord) error
}

// One authority per verified login/worker pair. mu protects only in-memory
// publication. Disk serialization and the worker pump never share a lock.
type hostAudioAuthority struct {
	ctx     context.Context
	sid     string
	store   audioPolicyStore
	allowed func() bool
	admit   func() (func(), error)
	wake    chan struct{}
	writes  sync.Mutex
	join    sync.WaitGroup

	mu          sync.Mutex
	status      hostAudioStatus
	frame       manageipc.AudioSnapshot
	seen        map[string]hostAudioRequest
	recent      [256]string
	next        int
	closing     chan struct{}
	drained     chan struct{}
	pending     bool
	recovering  bool
	failed      bool
	detached    bool
	workerReady bool
}

func newAudioAuthority(ctx context.Context, sid, worker string, store audioPolicyStore, allowed func() bool, migrated func(hostAudioPolicyRecord) bool) *hostAudioAuthority {
	a := &hostAudioAuthority{ctx: ctx, sid: sid, store: store, allowed: allowed, wake: make(chan struct{}, 1), seen: make(map[string]hostAudioRequest)}
	a.status = unavailableAudio()
	a.status.WorkerInstance = worker
	a.frame = manageipc.AudioSnapshot{Revision: 1, Generation: new(uint64(0)), Mode: "off"}
	if store == nil {
		a.status.Reason = "缺少已验证的主机或兼容回退版本"
		return a
	}
	record, dirty, err := store.read(sid)
	firstLogin := migrated != nil && migrated(record)
	gen, valid := audioGeneration(record.Generation)
	if err != nil || !valid {
		a.store = nil
		a.status.Reason = "声音共享策略不可用，已阻断"
		return a
	}
	a.frame.Generation = &gen
	a.status.Generation = record.Generation
	a.status.Configured = record.Mode
	a.status.Saved = !dirty
	a.status.Reason = ""
	switch {
	case firstLogin && dirty && record.Mode == "endpoint":
		a.recovering = true
		a.status.Reason = "等待本机确认"
	case record.Mode == "process":
		a.status.Reason = "此版本未验证跨设备采集，已保持无声"
	case dirty || record.Mode == "endpoint":
		a.status.Configured = "off"
		a.status.Reason = "上次关闭未确认，请在本机重新确认"
	}
	return a
}

func (a *hostAudioAuthority) viewLocked() hostAudioStatus {
	s := a.status
	if a.detached || a.ctx.Err() != nil {
		return unavailableAudio()
	}
	s.CanElevate = s.Capable && s.Applied && s.State != "closing" && a.admit != nil && a.store != nil &&
		!a.pending && !a.failed && a.closing == nil && a.allowed()
	if !s.Capable && s.Reason == "" {
		s.Reason = "主机音频组件未就绪或版本不兼容"
	}
	return s
}

func (a *hostAudioAuthority) rememberLocked(q hostAudioRequest) {
	// CAS and worker binding fence old elevations beyond the replay window.
	delete(a.seen, a.recent[a.next])
	a.recent[a.next] = q.RequestID
	a.next = (a.next + 1) % len(a.recent)
	a.seen[q.RequestID] = q
}

func (a *hostAudioAuthority) detach() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.detached = true
	a.recovering = false
	a.publishLocked("off")
}

func (a *hostAudioAuthority) view() hostAudioStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.viewLocked()
}

func (a *hostAudioAuthority) snapshot() manageipc.AudioSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.frame
}

func (a *hostAudioAuthority) publishLocked(mode string) {
	gen, _ := audioGeneration(a.status.Generation)
	a.frame = manageipc.AudioSnapshot{Revision: a.frame.Revision + 1, Generation: &gen, Mode: mode}
	a.status.Applied = false
	a.status.Revoked = false
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// An ACK for a previously sent snapshot cannot end a newer revocation.
func (a *hostAudioAuthority) acknowledge(sent manageipc.AudioSnapshot, state string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.detached || sent.Revision < a.frame.Revision {
		return nil
	}
	if sent.Revision != a.frame.Revision || sent.Generation == nil || *sent.Generation != *a.frame.Generation || sent.Mode != a.frame.Mode ||
		sent.Mode == "off" && state != "closing" && state != "off" ||
		sent.Mode == "endpoint" && state != "active" && state != "ready" && state != "blocked" {
		return manageipc.ErrInvalidFrame
	}
	s := &a.status
	a.workerReady = true
	s.Capable = a.store != nil
	s.Active = "none"
	s.Applied = true
	s.Revoked = state == "off"
	if a.closing != nil {
		if state == "off" && a.drained != nil {
			close(a.drained)
			a.drained = nil
		}
		return nil
	}
	s.State = state
	if state == "active" {
		s.Active = "endpoint"
	}
	if sent.Mode == "endpoint" {
		s.Reason = ""
		if state == "blocked" {
			s.Reason = "本机播放或其他音频会话占用，已暂停共享"
		}
	}
	if s.Reason != "" && state == "off" {
		s.State = "blocked"
	}
	if a.recovering && state == "off" {
		a.recovering = false
		if a.admit != nil && a.allowed() && a.ctx.Err() == nil {
			q := hostAudioRequest{Version: 1, Op: audioApplyOp, Intent: "endpoint", RequestID: manageipc.NewID(), ExpectedGeneration: s.Generation, WorkerInstance: s.WorkerInstance}
			a.pending = true
			a.join.Go(func() { _ = a.enable(a.ctx, q, sent.Revision) })
		}
	}
	return nil
}

type audioAuthorityKey struct{}

// Only the verified B2 service handler installs this private context value.
// No remote signaling or ordinary preference handler calls this function.
func applyHostAudioPolicy(ctx context.Context, req hostAudioRequest) (hostAudioStatus, error) {
	a, _ := ctx.Value(audioAuthorityKey{}).(*hostAudioAuthority)
	if a == nil || !req.valid() || ctx.Err() != nil || a.ctx.Err() != nil {
		return unavailableAudio(), manageipc.ErrAccessDenied
	}
	a.mu.Lock()
	if a.detached {
		a.mu.Unlock()
		return unavailableAudio(), manageipc.ErrAccessDenied
	}
	if req.Op == audioStatusOp {
		defer a.mu.Unlock()
		return a.viewLocked(), nil
	}
	if prior, ok := a.seen[req.RequestID]; ok {
		defer a.mu.Unlock()
		if prior != req {
			return a.viewLocked(), manageipc.ErrOperationMismatch
		}
		// Return the current projection, never replay an obsolete allow.
		if a.pending || a.closing != nil {
			return a.viewLocked(), manageipc.ErrPending
		}
		if !a.status.Saved || !a.status.Applied || a.status.Configured != req.Intent {
			return a.viewLocked(), manageipc.ErrConflict
		}
		return a.viewLocked(), nil
	}
	if req.Op == audioStopOp {
		// Restrictions do not require a fresh generation or available disk.
		a.recovering = false
		a.rememberLocked(req)
		if !a.workerReady {
			// A legacy worker cannot acknowledge shutdown. Never leave a
			// pending write to be completed by a different process.
			a.publishLocked("off")
			a.status.State = "unconfirmed"
			a.status.Saved = false
			a.status.Reason = "主机音频组件未就绪，无法确认关闭"
			s := a.viewLocked()
			a.mu.Unlock()
			return s, manageipc.ErrAccessDenied
		}
		if a.closing == nil {
			a.closing = make(chan struct{})
			a.drained = make(chan struct{})
			a.publishLocked("off")
			a.status.State = "closing"
			a.status.Saved = false
			a.status.Reason = ""
			drained := a.drained
			a.join.Go(func() { a.finishStop(drained) })
		}
		done := a.closing
		a.mu.Unlock()
		select {
		case <-done:
			s := a.view()
			if !s.Revoked || !s.Saved {
				return s, errHostAudioDenied
			}
			return s, nil
		case <-ctx.Done():
		case <-time.After(150 * time.Millisecond):
		}
		return a.view(), manageipc.ErrPending
	}
	s := a.viewLocked()
	if req.WorkerInstance != s.WorkerInstance || req.ExpectedGeneration != s.Generation {
		a.mu.Unlock()
		return s, manageipc.ErrConflict
	}
	if !s.CanElevate || req.Intent != "endpoint" {
		a.mu.Unlock()
		return s, manageipc.ErrAccessDenied
	}
	a.rememberLocked(req)
	a.pending = true
	rev := a.frame.Revision
	a.mu.Unlock()
	err := a.enable(ctx, req, rev)
	return a.view(), err
}

func (a *hostAudioAuthority) enable(ctx context.Context, q hostAudioRequest, revision uint64) error {
	release, err := a.admit()
	if err != nil {
		a.mu.Lock()
		a.pending = false
		a.mu.Unlock()
		return err
	}
	defer release()
	a.writes.Lock()
	defer a.writes.Unlock()
	a.mu.Lock()
	eligible := a.frame.Revision == revision && a.allowed() && a.ctx.Err() == nil && ctx.Err() == nil
	a.mu.Unlock()
	var record hostAudioPolicyRecord
	err = manageipc.ErrAccessDenied
	if eligible {
		record, err = a.persist(q.ExpectedGeneration, q.Intent)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = false
	if record.Generation != "" {
		a.status.Generation = record.Generation
	}
	if a.frame.Revision != revision {
		return manageipc.ErrConflict
	}
	if err != nil || ctx.Err() != nil || a.ctx.Err() != nil || !a.allowed() {
		a.publishLocked("off")
		a.failed = true
		a.status.Saved = false
		a.status.State = "blocked"
		a.status.Reason = audioSaveUnconfirmed
		return errHostAudioDenied
	}
	a.status.Configured = record.Mode
	a.status.Saved = true
	a.status.Reason = ""
	a.status.State = "ready"
	a.publishLocked(record.Mode)
	return nil
}

func (a *hostAudioAuthority) finishStop(drained <-chan struct{}) {
	select {
	case <-a.ctx.Done():
		return // no ACK, no Dirty clearance
	case <-drained:
	}
	a.writes.Lock()
	defer a.writes.Unlock()
	a.mu.Lock()
	expected := a.status.Generation
	a.mu.Unlock()
	record, err := a.persist(expected, "off")
	a.mu.Lock()
	defer a.mu.Unlock()
	defer close(a.closing)
	a.closing = nil
	a.status.Active = "none"
	a.status.Configured = "off"
	if record.Generation != "" {
		a.status.Generation = record.Generation
	}
	a.failed = err != nil
	if err != nil {
		a.status.Reason = audioSaveUnconfirmed
		a.status.State = "blocked"
		return
	}
	a.status.State = "off"
	a.status.Saved = true
}

// Encode only the fixed public fields in the existing Wire v2 projection.
// A revocation ACK and a successful save are independent facts.
func audioProjection(s hostAudioStatus, err error) manageipc.Reply {
	n, _ := audioGeneration(s.Generation)
	r := manageipc.Reply{Code: "ok", Generation: n, Phase: s.State}
	if err != nil {
		r.Code = "unavailable"
		for _, known := range []error{manageipc.ErrConflict, manageipc.ErrAccessDenied, manageipc.ErrBusy, manageipc.ErrOperationMismatch, manageipc.ErrPending} {
			if errors.Is(err, known) {
				r.Code = known.Error()
			}
		}
	}
	r.Body.Page = []manageipc.Projection{
		{ID: s.WorkerInstance, Status: s.Configured, Revision: n},
		{ID: "active", Status: s.Active},
		{ID: "reason", Status: s.Reason},
	}
	for _, flag := range []struct {
		name string
		on   bool
	}{
		{"capable", s.Capable}, {"canElevate", s.CanElevate}, {"saved", s.Saved}, {"applied", s.Applied}, {"revoked", s.Revoked},
	} {
		if flag.on {
			r.Body.Page = append(r.Body.Page, manageipc.Projection{ID: flag.name, Status: "yes"})
		}
	}
	return r
}

func readAudioProjection(r manageipc.Reply) (hostAudioStatus, error) {
	p := r.Body.Page
	if len(p) < 3 || !manageipc.ValidID(p[0].ID) || p[0].Revision != r.Generation || p[1].ID != "active" || p[2].ID != "reason" {
		return unavailableAudio(), errHostAudioDenied
	}
	s := hostAudioStatus{Generation: strconv.FormatUint(r.Generation, 10), WorkerInstance: p[0].ID, Configured: p[0].Status,
		Active: p[1].Status, Reason: p[2].Status, State: r.Phase}
	flags := map[string]*bool{"capable": &s.Capable, "canElevate": &s.CanElevate, "saved": &s.Saved, "applied": &s.Applied, "revoked": &s.Revoked}
	for _, row := range p[3:] {
		on := flags[row.ID]
		if on == nil || *on || row.Status != "yes" {
			return unavailableAudio(), errHostAudioDenied
		}
		*on = true
	}
	if !s.validProjection() {
		return unavailableAudio(), errHostAudioDenied
	}
	switch r.Code {
	case "ok":
		return s, nil
	case "pending":
		return s, manageipc.ErrPending
	case "conflict":
		return s, manageipc.ErrConflict
	case "busy":
		return s, manageipc.ErrBusy
	case "unavailable":
		return s, errHostAudioDenied
	case "operation-mismatch":
		return s, manageipc.ErrOperationMismatch
	default:
		return s, manageipc.ErrAccessDenied
	}
}

func (s hostAudioStatus) validProjection() bool {
	if s.Configured != "off" && s.Configured != "endpoint" && s.Configured != "process" ||
		s.Active != "none" && s.Active != "endpoint" ||
		s.CanElevate && (!s.Capable || !s.Applied) || s.Revoked && (!s.Applied || s.Active != "none") {
		return false
	}
	switch s.State {
	case "off":
		return s.Capable && s.Revoked && s.Saved && s.Configured == "off"
	case "active", "ready":
		return s.Capable && s.Saved && !s.Revoked && s.Configured == "endpoint" && s.Generation != "0" &&
			(s.State == "ready" && s.Active == "none" || s.State == "active" && s.Applied && s.Active == "endpoint")
	case "closing":
		return !s.CanElevate
	case "blocked":
		return s.Reason != ""
	case "unconfirmed":
		return !s.Capable && !s.CanElevate && s.Active == "none"
	default:
		return false
	}
}

func audioQuery() hostAudioRequest {
	return hostAudioRequest{Version: 1, Op: audioStatusOp, Intent: "query", RequestID: manageipc.NewID(), ExpectedGeneration: "0"}
}
