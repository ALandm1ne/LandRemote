//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
	"landremote/internal/transfer"
	"landremote/internal/wintransfer"
)

const (
	fileManagerTaskLimit     = 64
	fileManagerDirTimeout    = 10 * time.Second
	fileManagerTextLimit     = 4096
	fileManagerGrantInterval = 50 * time.Millisecond
	fileManagerIdleTimeout   = 2 * time.Minute
)

var (
	errFileManagerUnavailable = errors.New("文件管理不可用")
	errFileManagerQueue       = errors.New("传输队列已满")
	errFileManagerTask        = errors.New("此任务无法执行该操作")
	errFileManagerCancelled   = errors.New("已取消")
	errFileManagerFailed      = errors.New("文件传输失败，可重试")
)

func init() {
	newTransferV2Session = startTransferV2
	resolveLocalFileManagerRoots = func(roots []fileManagerQuickRoot) { resolveKnownRoots(0, roots) }
	localFileManagerDrives = func() ([]transfer.DirEntry, error) {
		drives, err := transfer.ReadyDrives("")
		return drives.Entries(), err
	}
	openLocalManagerDirectory = func(p string) (*os.File, error) {
		target, err := transfer.ParseManagerPath(p, true)
		if err != nil || target.Drive == "" {
			return nil, transfer.ErrPathOutsideRoot
		}
		root, err := transfer.NewJailRoot(target.Drive + "\\")
		if err != nil {
			return nil, err
		}
		defer root.Close()
		return root.OpenDirectory(target.Rel)
	}
}

func resolveKnownRoots(token windows.Token, roots []fileManagerQuickRoot) {
	folders := []*windows.KNOWNFOLDERID{windows.FOLDERID_Desktop, windows.FOLDERID_Downloads, windows.FOLDERID_Documents}
	for i, folder := range folders {
		if p, err := token.KnownFolderPath(folder, windows.KF_FLAG_DONT_VERIFY); err == nil && validLocalFileManagerPath(p, false) {
			roots[i+2].Path = p
		}
	}
}

func interactiveFileManagerProfile() (string, error) {
	var token windows.Token
	err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token)
	if errors.Is(err, windows.ERROR_NO_TOKEN) {
		err = windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token)
	}
	if err != nil {
		return "", transfer.ErrPermissionDenied
	}
	defer token.Close()
	account, err := token.GetTokenUser()
	if err != nil || account.User.Sid.IsWellKnown(windows.WinLocalSystemSid) ||
		account.User.Sid.IsWellKnown(windows.WinLocalServiceSid) ||
		account.User.Sid.IsWellKnown(windows.WinNetworkServiceSid) {
		return "", transfer.ErrPermissionDenied
	}
	var session, size uint32
	if err := windows.GetTokenInformation(token, windows.TokenSessionId,
		(*byte)(unsafe.Pointer(&session)), 4, &size); err != nil ||
		size != 4 || session == 0 || session != windows.WTSGetActiveConsoleSessionId() {
		return "", transfer.ErrPermissionDenied
	}
	dir, err := token.GetUserProfileDirectory()
	if err != nil || !filepath.IsAbs(dir) || session != windows.WTSGetActiveConsoleSessionId() {
		return "", transfer.ErrPermissionDenied
	}
	return dir, nil
}

type fileManagerAttempt struct {
	id          uint64
	task        fileManagerTask
	grant       sharingGrant
	ctx         context.Context
	stop        context.CancelCauseFunc
	finished    chan fileManagerOutcome
	progress    transfer.Progress
	updated     time.Time
	speed       int64
	sampleBytes int64
}

type fileManagerOutcome struct {
	result transfer.ResumeResult
	err    error
}

type fileManagerControl struct {
	Op             string                  `json:"op"`
	TransferID     uint64                  `json:"transferId,omitempty"`
	RemotePath     string                  `json:"remotePath,omitempty"`
	ConflictPolicy transfer.ConflictPolicy `json:"conflictPolicy,omitempty"`
	Cancel         bool                    `json:"cancel,omitempty"`
	ID             uint64                  `json:"id,omitempty"`
	Chunks         uint64                  `json:"chunks,omitempty"`
	Available      bool                    `json:"available,omitempty"`
	MultiDrive     bool                    `json:"multiDrive,omitempty"`
	Home           string                  `json:"home,omitempty"`
	QuickRoots     []fileManagerQuickRoot  `json:"quickRoots,omitempty"`
}

type fileManagerFrame struct {
	data    []byte
	kind    transfer.FrameType
	id      uint64
	grant   sharingGrant
	expires time.Time
}

type fileManagerSend struct {
	*fileManagerAttempt
	window   sendWindow
	sent     atomic.Uint64
	activity atomic.Int64
}

type pairedTransferV2 struct {
	epoch         *sharingEpoch
	dc            *webrtc.DataChannel
	ctx           context.Context
	stop          context.CancelFunc
	sender        *transfer.ResumableSender
	sending       atomic.Pointer[fileManagerSend]
	peerAvailable atomic.Bool
	peerRoots     atomic.Pointer[fileManagerRoots]
	// A profile fixture stays single-root unless the test explicitly maps drives.
	fileDrives  atomic.Pointer[transfer.DriveRoots]
	requestID   atomic.Uint64
	receive     chan fileManagerFrame
	directories chan fileManagerFrame
	pulls       chan *fileManagerAttempt
	wake        chan struct{}
	receiveWake chan struct{}

	mu        sync.Mutex
	nextID    uint64
	tasks     []*fileManagerTask
	queued    []*fileManagerTask
	active    *fileManagerAttempt
	download  *fileManagerAttempt
	hostPulls map[uint64]*fileManagerAttempt
	pending   map[uint64]chan transfer.DirResponse
}

func startTransferV2(s *sharingEpoch, d *webrtc.DataChannel) fileManagerSession {
	ctx, stop := context.WithCancel(s.ctx)
	var seed [8]byte
	rand.Read(seed[:])
	v := &pairedTransferV2{
		epoch: s, dc: d, ctx: ctx, stop: stop,
		nextID:      binary.BigEndian.Uint64(seed[:]) & ((1 << 52) - 2),
		receive:     make(chan fileManagerFrame, diskWindowChunks+8),
		directories: make(chan fileManagerFrame, 8),
		pulls:       make(chan *fileManagerAttempt, 1),
		hostPulls:   make(map[uint64]*fileManagerAttempt),
		pending:     make(map[uint64]chan transfer.DirResponse),
		wake:        make(chan struct{}, 1), receiveWake: make(chan struct{}, 1),
	}
	v.sender = transfer.NewResumableSender(fileManagerTransport{DataChannel: d, manager: v})
	d.OnMessage(v.onMessage)
	for _, work := range []func(){v.watchGrant, v.runDirectories, v.runReceiver, v.runTasks} {
		s.workers.Go(work)
	}
	return v
}

func (v *pairedTransferV2) close() { v.stop() }

func (v *pairedTransferV2) ready() bool {
	return v.ctx.Err() == nil && v.dc.ReadyState() == webrtc.DataChannelStateOpen &&
		v.epoch.grant().Files && (!v.epoch.controller || v.peerAvailable.Load())
}

func (v *pairedTransferV2) control(c fileManagerControl) error {
	b, err := json.Marshal(c)
	if err != nil || len(b) > fileManagerTextLimit {
		return transfer.ErrInvalidRequest
	}
	return v.dc.SendText(string(b))
}

// The transfer package encodes successful directory results and owns the
// resumable protocol. Only standalone session-level control needs framing.
func fileManagerPacket(kind transfer.FrameType, id uint64, body []byte) []byte {
	b := make([]byte, 10+len(body))
	b[0], b[1] = fileTransferVersionV2, byte(kind)
	binary.BigEndian.PutUint64(b[2:10], id)
	copy(b[10:], body)
	return b
}

func (v *pairedTransferV2) directoryError(id uint64, code transfer.DirErrorCode) {
	b, _ := json.Marshal(transfer.DirResponse{Error: code})
	_ = v.dc.Send(fileManagerPacket(transfer.DirResponseFrame, id, b))
}

func fileManagerPulse(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (v *pairedTransferV2) watchGrant() {
	tick := time.NewTicker(fileManagerGrantInterval)
	defer tick.Stop()
	var published *bool
	for {
		_, _, changed := v.epoch.prefs.snapshot()
		grant := v.epoch.grant()
		if !v.epoch.controller && v.dc.ReadyState() == webrtc.DataChannelStateOpen &&
			(published == nil || *published != grant.Files) {
			allowed := grant.Files
			if v.control(fileManagerControl{Op: "availability", Available: allowed}) == nil {
				published = &allowed
				if allowed && v.multiDrive() {
					v.publishRoots(grant)
				}
			}
		}
		if send := v.sending.Load(); send != nil {
			switch {
			case !send.grant.sameFiles(grant):
				send.stop(transfer.ErrPermissionDenied)
			case time.Since(time.Unix(0, send.activity.Load())) > fileManagerIdleTimeout:
				send.stop(errFileManagerFailed)
			}
		}
		v.mu.Lock()
		if active := v.active; active != nil && !active.grant.sameFiles(grant) {
			active.stop(transfer.ErrPermissionDenied)
		}
		v.mu.Unlock()
		fileManagerPulse(v.receiveWake)
		select {
		case <-v.ctx.Done():
			return
		case <-changed:
		case <-tick.C:
		}
	}
}

type fileManagerTransport struct {
	*webrtc.DataChannel
	manager  *pairedTransferV2
	receiver *fileManagerReceive
}

func (t fileManagerTransport) OnBufferedAmountLow(n uint64, f func()) {
	t.SetBufferedAmountLowThreshold(n)
	t.DataChannel.OnBufferedAmountLow(f)
}

func (t fileManagerTransport) Send(b []byte) error {
	k, id, err := transfer.InspectV2(b)
	if err != nil {
		return err
	}
	switch k {
	case transfer.ResumePauseFrame, transfer.ResumeCancelFrame, transfer.ResumeRejectFrame:
		return t.DataChannel.Send(b)
	}
	v := t.manager
	if r := t.receiver; r != nil {
		if k == transfer.ResumeResultFrame {
			if err := decodeQtJSON(b[10:], &r.result); err != nil {
				return err
			}
		}
		if k == transfer.ResumeOfferFrame {
			var offer transfer.ResumeOffer
			if decodeQtJSON(b[10:], &offer) == nil && offer.Skipped {
				r.result = transfer.ResumeResult{FileID: offer.FileID, RelativePath: r.query.RelativePath, Skipped: true}
			}
		}
		if !r.grant.sameFiles(v.epoch.grant()) {
			return transfer.ErrPermissionDenied
		}
		return t.DataChannel.Send(b)
	}
	a := v.sending.Load()
	if a == nil || a.id != id || !a.grant.sameFiles(v.epoch.grant()) {
		return transfer.ErrPermissionDenied
	}
	if k == transfer.ResumeChunkFrame {
		if err := a.window.wait(); err != nil {
			return err
		}
		if !a.grant.sameFiles(v.epoch.grant()) {
			return transfer.ErrPermissionDenied
		}
		a.window.sent++
		a.sent.Store(a.window.sent)
	}
	if err := context.Cause(a.ctx); err != nil {
		return err
	}
	a.activity.Store(time.Now().UnixNano())
	return t.DataChannel.Send(b)
}

func (v *pairedTransferV2) onMessage(m webrtc.DataChannelMessage) {
	if v.ctx.Err() != nil {
		return
	}
	if m.IsString {
		v.onControl(m.Data)
		return
	}
	k, id, err := transfer.InspectV2(m.Data)
	if err != nil {
		return
	}
	switch k {
	case transfer.DirRequestFrame:
		grant := v.epoch.grant()
		if v.epoch.controller || !grant.Files {
			v.directoryError(id, transfer.ErrPermissionDenied)
			return
		}
		select {
		case v.directories <- fileManagerFrame{m.Data, k, id, grant, time.Now().Add(fileManagerDirTimeout)}:
		default:
			v.directoryError(id, transfer.ErrLimitExceeded)
		}
	case transfer.DirResponseFrame:
		r, err := transfer.DecodeDirResponse(m.Data)
		if err != nil {
			return
		}
		v.mu.Lock()
		pending := v.pending[id]
		v.mu.Unlock()
		select {
		case pending <- r:
		default:
		}
	default:
		if (id&1 == 1) == v.epoch.controller {
			switch k {
			case transfer.ResumeOfferFrame, transfer.ResumeAcceptFrame, transfer.ResumeResultFrame,
				transfer.ResumeRejectFrame, transfer.ResumePauseFrame, transfer.ResumeCancelFrame:
				_ = v.sender.Handle(m.Data)
				// Sender.Handle cancels the engine; also release a disk wait.
				if a := v.sending.Load(); a != nil && a.id == id {
					switch k {
					case transfer.ResumeRejectFrame:
						a.stop(errFileManagerFailed)
					case transfer.ResumePauseFrame:
						a.stop(transfer.ErrPaused)
					case transfer.ResumeCancelFrame:
						a.stop(errFileManagerCancelled)
					}
				}
			}
			return
		}
		switch k {
		case transfer.ResumeQueryFrame, transfer.ResumeProofFrame, transfer.ResumeChunkFrame,
			transfer.ResumeDoneFrame, transfer.ResumePauseFrame, transfer.ResumeCancelFrame, transfer.ResumeRejectFrame:
			select {
			case v.receive <- fileManagerFrame{data: m.Data, kind: k, id: id, grant: v.epoch.grant()}:
			default:
				v.stop()
				_ = v.dc.Close()
			}
		}
	}
}

func (v *pairedTransferV2) onControl(b []byte) {
	var c fileManagerControl
	if len(b) > fileManagerTextLimit || decodeQtJSON(b, &c) != nil {
		return
	}
	switch c.Op {
	case "roots":
		if v.epoch.controller && v.peerAvailable.Load() && c.MultiDrive && validRemoteRoots(c) {
			v.peerRoots.Store(&fileManagerRoots{Home: c.Home, QuickRoots: c.QuickRoots})
		}
	case "availability":
		if v.epoch.controller {
			if !c.Available {
				v.peerRoots.Store(nil)
			}
			v.peerAvailable.Store(c.Available)
			if !c.Available {
				v.mu.Lock()
				if v.active != nil {
					v.active.stop(transfer.ErrPermissionDenied)
				}
				v.mu.Unlock()
				fileManagerPulse(v.receiveWake)
			}
		}
	case "credit":
		if a := v.sending.Load(); a != nil && a.id == c.ID &&
			c.Chunks <= a.sent.Load() && c.Chunks > a.window.consumed.Load() {
			a.window.consumed.Store(c.Chunks)
			fileManagerPulse(a.window.wake)
		}
	case "pull", "pull_stop":
		if !v.epoch.controller && c.TransferID != 0 && c.TransferID&1 == 0 {
			v.handlePull(c)
		}
	}
}

func (v *pairedTransferV2) handlePull(c fileManagerControl) {
	v.mu.Lock()
	defer v.mu.Unlock()
	previous := v.hostPulls[c.TransferID]
	if c.Op == "pull_stop" {
		if previous != nil {
			sending := v.sending.Load()
			if c.Cancel {
				if sending != nil && sending.fileManagerAttempt == previous {
					v.sender.Cancel()
				}
				previous.stop(errFileManagerCancelled)
			} else {
				if sending != nil && sending.fileManagerAttempt == previous {
					v.sender.Pause()
				}
				previous.stop(transfer.ErrPaused)
			}
		}
		return
	}
	grant := v.epoch.grant()
	if !grant.Files || len(v.hostPulls) >= 2 || previous != nil && previous.ctx.Err() == nil {
		_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, c.TransferID, nil))
		return
	}
	a := v.newAttempt(fileManagerTask{
		id: c.TransferID, RemotePath: c.RemotePath, ConflictPolicy: c.ConflictPolicy,
	}, grant)
	select {
	case v.pulls <- a:
		v.hostPulls[a.id] = a
	default:
		a.stop(errFileManagerFailed)
		_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, a.id, nil))
	}
}

// Take a fresh interactive token for v2 work. Keeping its lifetime separate
// from clipboard/v1 prevents reusing an earlier console user's token.
func (v *pairedTransferV2) userContext() (func(func() error) error, func(), error) {
	backend := v.epoch.backend
	if backend == nil || backend.storage == nil {
		return nil, nil, transfer.ErrPermissionDenied
	}
	_, asUser, closeUser, err := backend.storage()
	if err != nil || asUser == nil {
		if closeUser != nil {
			_ = closeUser()
		}
		return nil, nil, transfer.ErrPermissionDenied
	}
	return asUser, func() {
		if closeUser != nil {
			_ = closeUser()
		}
	}, nil
}

func (v *pairedTransferV2) profile() (string, error) {
	if root := v.epoch.backend.fileProfile; root != nil {
		return root()
	}
	return interactiveFileManagerProfile()
}

func (v *pairedTransferV2) remoteRoots() *fileManagerRoots { return v.peerRoots.Load() }

func (v *pairedTransferV2) multiDrive() bool {
	return v.epoch.backend.fileProfile == nil || v.fileDrives.Load() != nil
}

// Call only under asUser, after verifying the active console profile.
func (v *pairedTransferV2) drives(only string) (transfer.DriveRoots, error) {
	if fake := v.fileDrives.Load(); fake != nil {
		return *fake, nil
	}
	if v.epoch.backend.fileProfile != nil {
		return nil, transfer.ErrPathOutsideRoot
	}
	return transfer.ReadyDrives(only)
}

func validRemoteRoots(c fileManagerControl) bool {
	valid := func(s string) bool {
		p, err := transfer.ParseManagerPath(s, true)
		return err == nil && p.Drive != "" && p.String() == s
	}
	if c.Home != "" && !valid(c.Home) || len(c.QuickRoots) > 5 {
		return false
	}
	for _, root := range c.QuickRoots {
		if root.Path != transfer.Computer && !valid(root.Path) {
			return false
		}
	}
	return true
}

func (v *pairedTransferV2) publishRoots(grant sharingGrant) {
	asUser, closeUser, err := v.userContext()
	if err != nil {
		return
	}
	defer closeUser()
	c := fileManagerControl{Op: "roots", MultiDrive: true}
	err = asUser(func() error {
		home, err := v.profile()
		if err != nil {
			return err
		}
		if fake := v.fileDrives.Load(); fake != nil {
			// Tests use ordinary temporary directories for the profile and drives.
			mapped := ""
			for drive, root := range *fake {
				if rel, err := filepath.Rel(root, home); err == nil && filepath.IsLocal(rel) {
					mapped = filepath.Join(drive+"\\", rel)
					break
				}
			}
			home = mapped
		}
		roots := profileQuickRoots(home)
		roots[1].Name = "主目录"
		if v.epoch.backend.fileProfile == nil {
			// SHGetKnownFolderPath with a zero token can select the service account.
			var token windows.Token
			err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY|windows.TOKEN_IMPERSONATE, true, &token)
			if err == nil {
				defer token.Close()
			}
			if err == nil || errors.Is(err, windows.ERROR_NO_TOKEN) {
				resolveKnownRoots(token, roots)
			}
		}
		c.QuickRoots = roots[:1]
		for i := 1; i < len(roots); i++ {
			p, err := transfer.ParseManagerPath(roots[i].Path, true)
			if err != nil || p.Drive == "" {
				continue
			}
			roots[i].Path = p.String()
			if i == 1 {
				c.Home = p.String()
			}
			c.QuickRoots = append(c.QuickRoots, roots[i])
		}
		return nil
	})
	if err == nil && grant.sameFiles(v.epoch.grant()) && v.ctx.Err() == nil {
		if errors.Is(v.control(c), transfer.ErrInvalidRequest) {
			// Keep the capability usable even if redirected folders exceed the text budget.
			_ = v.control(fileManagerControl{Op: "roots", MultiDrive: true, QuickRoots: c.QuickRoots[:1]})
		}
	}
}

// Resolve both legacy profile paths and explicit drives under the same
// verified interactive user. Never authorize a drive from peer metadata.
func (v *pairedTransferV2) hostFile(path string) (profile, root string, target transfer.ManagerPath, err error) {
	profile, err = v.profile()
	if err != nil {
		return
	}
	target, err = transfer.ParseManagerPath(path, false)
	if err != nil {
		return
	}
	if target.Drive == "" {
		if target.IsComputer() && v.multiDrive() {
			err = transfer.ErrPermissionDenied
			return
		}
		root = profile
		return
	}
	drives, err := v.drives(target.Drive)
	if err != nil {
		return
	}
	root = drives[target.Drive]
	if root == "" {
		err = transfer.ErrPathOutsideRoot
	}
	return
}

func (v *pairedTransferV2) runDirectories() {
	for {
		select {
		case <-v.ctx.Done():
			return
		case f := <-v.directories:
			v.serveDirectory(f)
		}
	}
}

func (v *pairedTransferV2) serveDirectory(f fileManagerFrame) {
	q, err := transfer.DecodeDirRequest(f.data)
	if err != nil {
		v.directoryError(f.id, transfer.ErrInvalidRequest)
		return
	}
	code := transfer.ErrDirIO
	allowed := func() bool {
		return f.grant.sameFiles(v.epoch.grant()) && v.ctx.Err() == nil
	}
	if !allowed() {
		v.directoryError(f.id, transfer.ErrPermissionDenied)
		return
	}
	if time.Now().After(f.expires) {
		v.directoryError(f.id, transfer.ErrLimitExceeded)
		return
	}
	asUser, closeUser, err := v.userContext()
	if err != nil {
		v.directoryError(f.id, transfer.ErrPermissionDenied)
		return
	}
	defer closeUser()
	var reply []byte
	err = asUser(func() error {
		root, err := v.profile()
		if err != nil {
			return err
		}
		target, err := transfer.ParseManagerPath(q.Path, q.Op == transfer.DirList)
		if err != nil {
			return err
		}
		var response transfer.DirResponse
		if v.multiDrive() && (target.Drive != "" || target.IsComputer()) {
			drives, err := v.drives(target.Drive)
			if err != nil {
				return err
			}
			if !allowed() {
				return transfer.ErrPermissionDenied
			}
			if time.Now().After(f.expires) {
				return transfer.ErrLimitExceeded
			}
			response = drives.Do(q)
		} else {
			if v.multiDrive() && q.Op == transfer.DirRename {
				dest, err := transfer.ParseManagerPath(q.Destination, false)
				if err != nil {
					return err
				}
				if dest.IsComputer() || dest.Drive != "" {
					return transfer.ErrPathOutsideRoot
				}
			}
			dir, err := transfer.NewDirService(root)
			if err != nil {
				return err
			}
			defer dir.Close()
			if !allowed() {
				return transfer.ErrPermissionDenied
			}
			if time.Now().After(f.expires) {
				return transfer.ErrLimitExceeded
			}
			response = dir.Do(q)
		}
		reply, err = transfer.EncodeDirResponse(response)
		return err
	})
	if !allowed() || errors.Is(err, transfer.ErrPermissionDenied) || errors.Is(err, os.ErrPermission) {
		code = transfer.ErrPermissionDenied
	} else if errors.As(err, &code) {
		// Validated protocol errors carry no local path information.
	} else if err == nil {
		_ = v.dc.Send(reply)
		return
	}
	v.directoryError(f.id, code)
}

func (v *pairedTransferV2) dir(ctx context.Context, q transfer.DirRequest) (transfer.DirResponse, error) {
	if !v.epoch.controller || !v.ready() {
		return transfer.DirResponse{}, transfer.ErrPermissionDenied
	}
	ctx, cancel := context.WithTimeout(ctx, fileManagerDirTimeout)
	defer cancel()
	q.RequestID = v.requestID.Add(1)
	b, err := transfer.EncodeDirRequest(q)
	if err != nil {
		return transfer.DirResponse{}, transfer.ErrInvalidRequest
	}
	result := make(chan transfer.DirResponse, 1)
	v.mu.Lock()
	if len(v.pending) == cap(v.directories) {
		v.mu.Unlock()
		return transfer.DirResponse{}, transfer.ErrLimitExceeded
	}
	v.pending[q.RequestID] = result
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		delete(v.pending, q.RequestID)
		v.mu.Unlock()
	}()
	if err := v.dc.Send(b); err != nil {
		return transfer.DirResponse{}, errFileManagerUnavailable
	}
	select {
	case <-ctx.Done():
		return transfer.DirResponse{}, ctx.Err()
	case <-v.ctx.Done():
		return transfer.DirResponse{}, errFileManagerUnavailable
	case r := <-result:
		if !v.epoch.grant().Files {
			return transfer.DirResponse{}, transfer.ErrPermissionDenied
		}
		if r.Error != "" {
			return r, r.Error
		}
		return r, nil
	}
}

type fileManagerReceive struct {
	id        uint64
	grant     sharingGrant
	user      func(func() error) error
	closeUser func()
	store     *transfer.CheckpointStore
	receiver  *transfer.ResumableReceiver
	attempt   *fileManagerAttempt
	root      string
	profile   string
	query     transfer.ResumeQuery
	result    transfer.ResumeResult
	chunks    uint64
	updated   time.Time
}

type fileManagerCheckpoint struct {
	root, profile string
	query         transfer.ResumeQuery
}

func (v *pairedTransferV2) receiveAttempt(id uint64) *fileManagerAttempt {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.download != nil && v.download.id == id {
		return v.download
	}
	return nil
}

func (a *fileManagerAttempt) finish(result transfer.ResumeResult, err error) {
	select {
	case a.finished <- fileManagerOutcome{result, err}:
	default:
	}
}

func (v *pairedTransferV2) newReceiver(f fileManagerFrame, saved map[uint64]fileManagerCheckpoint) (*fileManagerReceive, error) {
	g := v.epoch.grant()
	if !f.grant.sameFiles(g) {
		return nil, transfer.ErrPermissionDenied
	}
	r := &fileManagerReceive{id: f.id, grant: g, updated: time.Now()}
	if v.epoch.controller {
		r.attempt = v.receiveAttempt(f.id)
		if r.attempt == nil || r.attempt.ctx.Err() != nil || !r.attempt.grant.sameFiles(g) {
			return nil, transfer.ErrPermissionDenied
		}
	}
	asUser, closeUser, err := v.userContext()
	if err != nil {
		return nil, err
	}
	r.user, r.closeUser = asUser, closeUser
	err = asUser(func() error {
		if !g.sameFiles(v.epoch.grant()) {
			return transfer.ErrPermissionDenied
		}
		var err error
		if r.attempt != nil {
			r.root = filepath.Dir(r.attempt.task.LocalPath)
			r.store, err = localCheckpointStore(r.root)
		} else {
			var q transfer.ResumeQuery
			if decodeQtJSON(f.data[10:], &q) != nil || q.TransferID != f.id || q.FileID != 1 {
				return transfer.ErrInvalidRequest
			}
			var target transfer.ManagerPath
			r.profile, r.root, target, err = v.hostFile(q.RelativePath)
			if err != nil {
				return err
			}
			r.store, err = transfer.NewDriveCheckpointStore(r.root, target.Drive)
		}
		return err
	})
	if err != nil {
		closeUser()
		return nil, err
	}
	r.receiver = transfer.NewResumableReceiver(fileManagerTransport{DataChannel: v.dc, manager: v, receiver: r}, r.store, func(q transfer.ResumeQuery) error {
		if !r.grant.sameFiles(v.epoch.grant()) || q.FileID != 1 {
			return transfer.ErrPermissionDenied
		}
		if a := r.attempt; a != nil {
			if a.ctx.Err() != nil || q.RelativePath != a.task.FileName || q.ConflictPolicy != a.task.ConflictPolicy {
				return transfer.ErrPermissionDenied
			}
			v.mu.Lock()
			a.task.checkpoint = q
			v.mu.Unlock()
		} else if prior, ok := saved[q.TransferID]; ok {
			if prior.profile != r.profile || prior.root != r.root || prior.query.RelativePath != q.RelativePath || prior.query.ConflictPolicy != q.ConflictPolicy {
				return transfer.ErrPermissionDenied
			}
		} else if len(saved) >= fileManagerTaskLimit {
			return transfer.ErrLimitExceeded
		}
		r.query = q
		if r.attempt == nil {
			saved[q.TransferID] = fileManagerCheckpoint{root: r.root, profile: r.profile, query: q}
		}
		return nil
	})
	return r, nil
}

func (r *fileManagerReceive) close(cause error) error {
	defer r.closeUser()
	return r.user(func() error {
		var err error
		switch {
		case errors.Is(cause, errFileManagerCancelled):
			err = r.receiver.Cancel()
		case errors.Is(cause, transfer.ErrPaused):
			err = r.receiver.Pause()
		default:
			err = r.receiver.Disconnect()
		}
		return errors.Join(err, r.store.Close())
	})
}

func (v *pairedTransferV2) runReceiver() {
	var r *fileManagerReceive
	saved := make(map[uint64]fileManagerCheckpoint)
	finish := func(cause error) {
		if errors.Is(cause, errFileManagerCancelled) && !r.grant.sameFiles(v.epoch.grant()) {
			cause = transfer.ErrPermissionDenied
		}
		err := r.close(cause)
		if r.attempt != nil {
			if r.result.RelativePath != "" {
				r.attempt.finish(r.result, nil)
			} else if err != nil && errors.Is(cause, errFileManagerCancelled) {
				r.attempt.finish(transfer.ResumeResult{}, errFileManagerFailed)
			} else {
				r.attempt.finish(transfer.ResumeResult{}, cause)
			}
		}
		if r.result.RelativePath != "" {
			delete(saved, r.id)
		}
		r = nil
	}
	defer func() {
		if r != nil {
			finish(v.ctx.Err())
		}
	}()
	for {
		if r != nil {
			grant := v.epoch.grant()
			switch {
			case r.attempt != nil && r.attempt.ctx.Err() != nil:
				finish(context.Cause(r.attempt.ctx))
			case !r.grant.sameFiles(grant):
				_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, r.id, nil))
				finish(transfer.ErrPermissionDenied)
			case time.Since(r.updated) > fileManagerIdleTimeout:
				_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, r.id, nil))
				finish(errFileManagerFailed)
			}
		}
		v.mu.Lock()
		waiting := v.download
		v.mu.Unlock()
		if (r == nil || r.attempt != waiting) && waiting != nil && waiting.ctx.Err() != nil {
			waiting.finish(transfer.ResumeResult{}, context.Cause(waiting.ctx))
		}
		select {
		case <-v.ctx.Done():
			return
		case <-v.receiveWake:
			continue
		case f := <-v.receive:
			if r != nil && r.id != f.id {
				if f.kind == transfer.ResumeQueryFrame {
					_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, f.id, nil))
				}
				continue
			}
			if f.kind == transfer.ResumeRejectFrame || f.kind == transfer.ResumePauseFrame || f.kind == transfer.ResumeCancelFrame {
				if r != nil {
					if f.kind == transfer.ResumeCancelFrame && f.grant.sameFiles(v.epoch.grant()) {
						if r.user(func() error { return r.receiver.Handle(f.data) }) == nil {
							delete(saved, f.id)
						}
					}
					finish(errFileManagerFailed)
				} else if f.kind == transfer.ResumeCancelFrame && !v.epoch.controller {
					if cp, ok := saved[f.id]; ok && v.discardCheckpoint(f.grant, cp, true) == nil {
						delete(saved, f.id)
					}
				} else if a := v.receiveAttempt(f.id); a != nil && f.kind == transfer.ResumeRejectFrame {
					a.finish(transfer.ResumeResult{}, errFileManagerFailed)
				}
				continue
			}
			if r == nil {
				if f.kind != transfer.ResumeQueryFrame {
					continue
				}
				var err error
				r, err = v.newReceiver(f, saved)
				if err != nil {
					_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, f.id, nil))
					if a := v.receiveAttempt(f.id); a != nil {
						a.finish(transfer.ResumeResult{}, errFileManagerFailed)
					}
					continue
				}
			}
			if !f.grant.sameFiles(r.grant) || !r.grant.sameFiles(v.epoch.grant()) ||
				r.attempt != nil && r.attempt.ctx.Err() != nil {
				continue
			}
			r.updated = time.Now()
			err := r.user(func() error {
				if !r.grant.sameFiles(v.epoch.grant()) || r.attempt != nil && r.attempt.ctx.Err() != nil {
					return transfer.ErrPermissionDenied
				}
				return r.receiver.Handle(f.data)
			})
			p := r.receiver.Snapshot()
			if r.attempt != nil {
				v.mu.Lock()
				r.attempt.publishProgress(p)
				v.mu.Unlock()
			}
			if f.kind == transfer.ResumeChunkFrame && err == nil {
				r.chunks++
				if r.chunks%(diskWindowChunks/2) == 0 {
					_ = v.control(fileManagerControl{Op: "credit", ID: r.id, Chunks: r.chunks})
				}
			}
			if err != nil || p.State == "complete" {
				finish(errFileManagerFailed)
			}
		}
	}
}

func (v *pairedTransferV2) discardCheckpoint(grant sharingGrant, cp fileManagerCheckpoint, host bool) error {
	if !grant.sameFiles(v.epoch.grant()) {
		return transfer.ErrPermissionDenied
	}
	asUser, closeUser, err := v.userContext()
	if err != nil {
		return err
	}
	defer closeUser()
	return asUser(func() error {
		if !grant.sameFiles(v.epoch.grant()) {
			return transfer.ErrPermissionDenied
		}
		var store *transfer.CheckpointStore
		var err error
		if host {
			profile, root, target, e := v.hostFile(cp.query.RelativePath)
			if e != nil || profile != cp.profile || root != cp.root || !grant.sameFiles(v.epoch.grant()) {
				return transfer.ErrPermissionDenied
			}
			store, err = transfer.NewDriveCheckpointStore(root, target.Drive)
		} else {
			store, err = localCheckpointStore(cp.root)
		}
		if err != nil {
			return err
		}
		defer store.Close()
		return store.Discard(cp.query)
	})
}

func localCheckpointStore(p string) (*transfer.CheckpointStore, error) {
	target, err := transfer.ParseManagerPath(p, true)
	if err != nil || target.Drive == "" {
		return nil, transfer.ErrPathOutsideRoot
	}
	return transfer.NewSubdirCheckpointStore(target.Drive+"\\", target.Rel)
}

func remoteTransferPath(p string, allowRoot, multi bool) (string, error) {
	target, err := transfer.ParseManagerPath(p, allowRoot)
	if err != nil {
		return "", err
	}
	if target.IsComputer() && multi {
		return "", transfer.ErrPermissionDenied
	}
	if target.Drive != "" && !multi {
		return "", transfer.ErrPathOutsideRoot
	}
	return target.String(), nil
}

func fileManagerPathForHandle(handle windows.Handle) (string, error) {
	buf := make([]uint16, 260)
	for {
		// Zero requests the normalized DOS-volume path.
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil || n == 0 || n > 32768 {
			return "", transfer.ErrPathOutsideRoot
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

func openLocalFileManagerSource(path string) (*os.File, int64, error) {
	target, err := transfer.ParseManagerPath(path, false)
	if err != nil || target.Drive == "" {
		return nil, 0, transfer.ErrPathOutsideRoot
	}
	return openFileManagerSource(target.Drive+"\\", target.Rel)
}

// The v2 package exposes jailed directory mutations and checkpoint storage.
// Use the same handle-relative Windows resolution for a read-only pull source.
func openFileManagerSource(root, rel string) (*os.File, int64, error) {
	// A validated volume root has no ancestors. The v1 pin helper excludes
	// mapped drives, so reserve it for profile roots below a volume.
	if filepath.Dir(root) != root {
		if err := wintransfer.CheckNoReparsePointEscape(root); err != nil {
			return nil, 0, transfer.ErrPathOutsideRoot
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, 0, err
	}
	defer dir.Close()
	var rootInfo windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &rootInfo); err != nil ||
		rootInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		rootInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, 0, transfer.ErrPathOutsideRoot
	}
	name, err := windows.NewNTUnicodeString(filepath.FromSlash(rel))
	if err != nil {
		return nil, 0, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(dir.Fd()), ObjectName: name,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	if err := windows.NtCreateFile(&handle, windows.FILE_GENERIC_READ, &attrs,
		&windows.IO_STATUS_BLOCK{}, nil, windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ,
		windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|
			windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		return nil, 0, err
	}
	f := os.NewFile(uintptr(handle), rel)
	var opened windows.ByHandleFileInformation
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() ||
		windows.GetFileInformationByHandle(handle, &opened) != nil ||
		opened.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		f.Close()
		return nil, 0, transfer.ErrPathOutsideRoot
	}
	rootPath, err := fileManagerPathForHandle(windows.Handle(dir.Fd()))
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	filePath, err := fileManagerPathForHandle(handle)
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	canonical, err := filepath.Rel(rootPath, filePath)
	if err != nil {
		f.Close()
		return nil, 0, transfer.ErrPathOutsideRoot
	}
	// A short DOS alias must pass the same checks as the actual name.
	if _, err := remoteTransferPath(canonical, false, false); err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func (v *pairedTransferV2) newAttempt(t fileManagerTask, g sharingGrant) *fileManagerAttempt {
	ctx, stop := context.WithCancelCause(v.ctx)
	return &fileManagerAttempt{id: t.id, task: t, grant: g, ctx: ctx, stop: stop,
		updated: time.Now(), finished: make(chan fileManagerOutcome, 1)}
}

func (a *fileManagerAttempt) publishProgress(p transfer.Progress) {
	const sampleInterval = 250 * time.Millisecond
	if elapsed := time.Since(a.updated); elapsed >= sampleInterval {
		if p.BytesTransferred >= a.sampleBytes {
			a.speed = int64(float64(p.BytesTransferred-a.sampleBytes) / elapsed.Seconds())
		}
		a.updated = time.Now()
		a.sampleBytes = p.BytesTransferred
	}
	a.progress = p
}

type fileManagerSource struct {
	*os.File
	activity *atomic.Int64
}

func (f fileManagerSource) Read(b []byte) (int, error) {
	n, err := f.File.Read(b)
	f.activity.Store(time.Now().UnixNano())
	return n, err
}

func (v *pairedTransferV2) runSender(a *fileManagerAttempt, host bool) (transfer.ResumeResult, error) {
	q := transfer.ResumeQuery{TransferID: a.id, FileID: 1, RelativePath: a.task.RemotePath, ConflictPolicy: a.task.ConflictPolicy}
	if !a.grant.sameFiles(v.epoch.grant()) {
		return transfer.ResumeResult{}, transfer.ErrPermissionDenied
	}
	asUser, closeUser, err := v.userContext()
	if err != nil {
		return transfer.ResumeResult{}, err
	}
	defer closeUser()
	var file *os.File
	err = asUser(func() error {
		if !a.grant.sameFiles(v.epoch.grant()) || a.ctx.Err() != nil {
			return transfer.ErrPermissionDenied
		}
		if !host {
			var err error
			file, q.TotalSize, err = openLocalFileManagerSource(a.task.LocalPath)
			return err
		}
		_, root, target, err := v.hostFile(a.task.RemotePath)
		if err != nil {
			return err
		}
		if !a.grant.sameFiles(v.epoch.grant()) || a.ctx.Err() != nil {
			return transfer.ErrPermissionDenied
		}
		q.RelativePath = filepath.Base(filepath.FromSlash(target.Rel))
		file, q.TotalSize, err = openFileManagerSource(root, target.Rel)
		return err
	})
	if err != nil {
		return transfer.ResumeResult{}, err
	}
	defer file.Close()
	interrupt := context.AfterFunc(a.ctx, func() { _ = file.Close() })
	defer interrupt()
	window := &fileManagerSend{fileManagerAttempt: a}
	window.window = sendWindow{id: a.id, ctx: a.ctx, wake: make(chan struct{}, 1)}
	window.activity.Store(time.Now().UnixNano())
	v.sending.Store(window)
	defer v.sending.CompareAndSwap(window, nil)
	// Opening and reading the source run under the same interactive token.
	var result transfer.ResumeResult
	err = asUser(func() error {
		var err error
		result, err = v.sender.Send(a.ctx, q, fileManagerSource{File: file, activity: &window.activity})
		return err
	})
	return result, err
}

func (v *pairedTransferV2) runTasks() {
	if !v.epoch.controller {
		for {
			select {
			case <-v.ctx.Done():
				return
			case a := <-v.pulls:
				if a.ctx.Err() == nil {
					if _, err := v.runSender(a, true); err != nil && a.ctx.Err() == nil {
						_ = v.dc.Send(fileManagerPacket(transfer.ResumeRejectFrame, a.id, nil))
					}
				}
				v.mu.Lock()
				if v.hostPulls[a.id] == a {
					delete(v.hostPulls, a.id)
				}
				v.mu.Unlock()
				a.stop(nil)
			}
		}
	}
	for {
		select {
		case <-v.ctx.Done():
			v.pauseQueued()
			return
		case <-v.wake:
		}
		for v.ctx.Err() == nil && v.runNextTask() {
		}
	}
}

func (v *pairedTransferV2) pauseQueued() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, t := range v.queued {
		t.State = "paused"
	}
	v.queued = nil
}

func (v *pairedTransferV2) runDownload(a *fileManagerAttempt) (transfer.ResumeResult, error) {
	v.mu.Lock()
	v.download = a
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		v.download = nil
		v.mu.Unlock()
	}()
	if err := v.control(fileManagerControl{
		Op: "pull", TransferID: a.id, RemotePath: a.task.RemotePath, ConflictPolicy: a.task.ConflictPolicy,
	}); err != nil {
		return transfer.ResumeResult{}, err
	}
	tick := time.NewTicker(fileManagerGrantInterval)
	defer tick.Stop()
	for {
		select {
		case out := <-a.finished:
			return out.result, out.err
		case <-a.ctx.Done():
			_ = v.control(fileManagerControl{Op: "pull_stop", TransferID: a.id, Cancel: errors.Is(context.Cause(a.ctx), errFileManagerCancelled)})
			fileManagerPulse(v.receiveWake)
			select {
			case out := <-a.finished:
				return out.result, out.err
			case <-v.ctx.Done():
				return transfer.ResumeResult{}, context.Cause(a.ctx)
			}
		case <-tick.C:
			v.mu.Lock()
			idle := time.Since(a.updated)
			v.mu.Unlock()
			if idle > fileManagerIdleTimeout {
				a.stop(errFileManagerFailed)
			}
		}
	}
}

func (v *pairedTransferV2) runNextTask() bool {
	g := v.epoch.grant()
	v.mu.Lock()
	if len(v.queued) == 0 {
		v.mu.Unlock()
		return false
	}
	t := v.queued[0]
	v.queued[0] = nil
	v.queued = v.queued[1:]
	a := v.newAttempt(*t, g)
	v.active = a
	t.State = "running"
	v.mu.Unlock()

	var result transfer.ResumeResult
	var err error
	switch {
	case !v.ready():
		err = transfer.ErrPermissionDenied
	case a.task.discard:
		if a.task.Direction == "upload" {
			err = v.dc.Send(fileManagerPacket(transfer.ResumeCancelFrame, a.id, nil))
		} else if a.task.checkpoint.TransferID != 0 {
			err = v.discardCheckpoint(g, fileManagerCheckpoint{root: filepath.Dir(a.task.LocalPath), query: a.task.checkpoint}, false)
		}
		if err == nil {
			err = errFileManagerCancelled
		}
	case a.task.Direction == "upload":
		result, err = v.runSender(a, false)
		if err != nil && errors.Is(context.Cause(a.ctx), errFileManagerCancelled) {
			// The engine sends cancel after a query. Also handle cancellation
			// during the prehash of a resumed attempt.
			if sendErr := v.dc.Send(fileManagerPacket(transfer.ResumeCancelFrame, a.id, nil)); sendErr != nil {
				err = errFileManagerFailed
			}
		}
	default:
		result, err = v.runDownload(a)
		if err != nil && errors.Is(context.Cause(a.ctx), errFileManagerCancelled) {
			v.mu.Lock()
			cp := a.task.checkpoint
			v.mu.Unlock()
			if cp.TransferID != 0 {
				discardErr := v.discardCheckpoint(g, fileManagerCheckpoint{root: filepath.Dir(a.task.LocalPath), query: cp}, false)
				if discardErr != nil {
					err = errFileManagerFailed
				}
			}
		}
	}

	v.mu.Lock()
	p := a.progress
	if t.Direction == "upload" && !a.task.discard {
		p = (*transfer.Sender)(v.sender).Snapshot()
	}
	if p.TransferID == a.id {
		t.BytesTotal, t.BytesTransferred = p.BytesTotal, p.BytesTransferred
	}
	t.checkpoint = a.task.checkpoint
	t.BytesPerSecond = 0
	t.discard = false
	cause := context.Cause(a.ctx)
	switch {
	case err == nil:
		t.State, t.ResolvedPath = "complete", result.RelativePath
		if result.Skipped {
			t.State = "skipped"
		} else {
			t.BytesTransferred = t.BytesTotal
		}
	case errors.Is(err, errFileManagerCancelled), errors.Is(cause, errFileManagerCancelled) && !errors.Is(err, errFileManagerFailed):
		t.State = "cancelled"
	case errors.Is(err, transfer.ErrPaused), errors.Is(cause, transfer.ErrPaused),
		errors.Is(err, transfer.ErrPermissionDenied), errors.Is(cause, transfer.ErrPermissionDenied), v.ctx.Err() != nil:
		t.State = "paused"
	default:
		t.State, t.Error = "failed", errFileManagerFailed.Error()
	}
	v.active = nil
	v.mu.Unlock()
	a.stop(nil)
	return true
}

func (v *pairedTransferV2) enqueue(direction string, paths []string, destination string, policy transfer.ConflictPolicy) error {
	if !v.epoch.controller || !v.ready() {
		return transfer.ErrPermissionDenied
	}
	if len(paths) == 0 || len(paths) > fileManagerTaskLimit || policy.Validate() != nil {
		return transfer.ErrInvalidRequest
	}
	multi := v.remoteRoots() != nil
	pending := make([]*fileManagerTask, 0, len(paths))
	for _, source := range paths {
		t := &fileManagerTask{Direction: direction, ConflictPolicy: policy, State: "queued"}
		switch direction {
		case "upload":
			if !validLocalFileManagerPath(source, false) {
				return transfer.ErrInvalidName
			}
			t.LocalPath = filepath.Clean(source)
			t.FileName = filepath.Base(t.LocalPath)
			dir, err := remoteTransferPath(destination, true, multi)
			if err != nil {
				return err
			}
			t.RemotePath, err = remoteTransferPath(strings.TrimPrefix(dir+"/"+t.FileName, "/"), false, multi)
			if err != nil {
				return err
			}
		case "download":
			if !validLocalFileManagerPath(destination, false) {
				return transfer.ErrInvalidName
			}
			var err error
			t.RemotePath, err = remoteTransferPath(source, false, multi)
			if err != nil {
				return err
			}
			t.FileName = filepath.Base(filepath.FromSlash(t.RemotePath))
			t.LocalPath = filepath.Join(destination, t.FileName)
			probe := fileManagerControl{Op: "pull", TransferID: 1 << 53, RemotePath: t.RemotePath, ConflictPolicy: policy}
			if b, _ := json.Marshal(probe); len(b) > fileManagerTextLimit {
				return transfer.ErrLimitExceeded
			}
		default:
			return transfer.ErrInvalidRequest
		}
		pending = append(pending, t)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.tasks)+len(pending) > fileManagerTaskLimit {
		return errFileManagerQueue
	}
	for _, t := range pending {
		v.nextID += 2
		t.id = v.nextID
		if direction == "upload" {
			t.id |= 1
		}
		t.ID = strconv.FormatUint(t.id, 10)
		v.tasks = append(v.tasks, t)
		v.queued = append(v.queued, t)
	}
	fileManagerPulse(v.wake)
	return nil
}

func (v *pairedTransferV2) taskAction(id uint64, action string) error {
	if !v.epoch.controller || !v.ready() {
		return transfer.ErrPermissionDenied
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, t := range v.tasks {
		if t.id != id {
			continue
		}
		switch action {
		case "pause", "cancel":
			if t.State == "queued" {
				for i, q := range v.queued {
					if q == t {
						copy(v.queued[i:], v.queued[i+1:])
						v.queued[len(v.queued)-1] = nil
						v.queued = v.queued[:len(v.queued)-1]
						break
					}
				}
				t.State = "paused"
			}
			if t.State == "running" && v.active != nil && v.active.id == id && !t.discard {
				a := v.active
				send := v.sending.Load()
				if action == "cancel" {
					if send != nil && send.id == id {
						v.sender.Cancel()
					}
					a.stop(errFileManagerCancelled)
				} else {
					if send != nil && send.id == id {
						v.sender.Pause()
					}
					a.stop(transfer.ErrPaused)
				}
				fileManagerPulse(v.receiveWake)
				return nil
			}
			if action == "pause" && t.State == "paused" {
				return nil
			}
			if action == "cancel" && (t.State == "paused" || t.State == "failed") {
				t.State, t.Error, t.discard = "queued", "", true
				v.queued = append(v.queued, t)
				fileManagerPulse(v.wake)
				return nil
			}
		case "resume":
			if t.State == "paused" || t.State == "failed" {
				t.State, t.Error = "queued", ""
				v.queued = append(v.queued, t)
				fileManagerPulse(v.wake)
				return nil
			}
		}
		break
	}
	return errFileManagerTask
}

func (v *pairedTransferV2) snapshot() []fileManagerTask {
	out := make([]fileManagerTask, 0)
	if !v.epoch.controller {
		return out
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, task := range v.tasks {
		t := *task
		if a := v.active; a != nil && a.id == t.id && !a.task.discard {
			if t.Direction == "upload" {
				p := (*transfer.Sender)(v.sender).Snapshot()
				if p.TransferID == t.id {
					a.publishProgress(p)
				}
			}
			if a.progress.TransferID == t.id {
				t.BytesTotal, t.BytesTransferred, t.BytesPerSecond = a.progress.BytesTotal, a.progress.BytesTransferred, a.speed
			}
		}
		out = append(out, t)
	}
	return out
}

func (v *pairedTransferV2) clearTasks() {
	if !v.epoch.controller {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	keep := v.tasks[:0]
	for _, t := range v.tasks {
		switch t.State {
		case "complete", "skipped", "cancelled":
		case "failed":
			t.discard = true
			v.queued = append(v.queued, t)
		default:
			keep = append(keep, t)
		}
	}
	clear(v.tasks[len(keep):])
	v.tasks = keep
	fileManagerPulse(v.wake)
}
