package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"landremote/internal/transfer"
)

const (
	fileManagerListLimit  = 1024
	fileManagerJobLimit   = 8
	fileManagerBatchLimit = 64
	fileManagerTimeout    = 10 * time.Second
	fileManagerPending    = "file-manager-pending"
)

type desktopFileManagerStatus struct {
	Available bool              `json:"available"`
	DeviceID  string            `json:"deviceId,omitempty"`
	Tasks     []fileManagerTask `json:"tasks"`
}

type fileManagerRequest struct {
	path, destination string
	paths             []string
	policy            transfer.ConflictPolicy
	recursive         bool
	id                uint64
	action            string
}

type fileManagerQuickRoot = transfer.QuickRoot

var resolveLocalFileManagerRoots func([]fileManagerQuickRoot)
var openLocalManagerDirectory = os.Open
var localFileManagerDrives = func() ([]transfer.DirEntry, error) {
	return []transfer.DirEntry{{Name: "/", IsDir: true}}, nil
}

type fileManagerRoots struct {
	Home       string
	QuickRoots []fileManagerQuickRoot
}

func (s *sharingEpoch) remoteFileRoots() *fileManagerRoots {
	if v, ok := s.fileManager().(interface{ remoteRoots() *fileManagerRoots }); ok {
		return v.remoteRoots()
	}
	return nil
}

func profileQuickRoots(home string) []fileManagerQuickRoot {
	return []fileManagerQuickRoot{
		{Name: "此电脑", Path: transfer.Computer},
		{Name: "用户目录", Path: home},
		{Name: "桌面", Path: filepath.Join(home, "Desktop")},
		{Name: "下载", Path: filepath.Join(home, "Downloads")},
		{Name: "文档", Path: filepath.Join(home, "Documents")},
	}
}

// Bare drive letters are selectors only when browsing. Never pass X: to
// Windows, where it means the drive's current working directory.
func validLocalFileManagerPath(p string, browsing bool) bool {
	if browsing && (p == "" || p == transfer.Computer) {
		return true
	}
	if filepath.Separator != '\\' {
		return filepath.IsAbs(p)
	}
	parsed, err := transfer.ParseManagerPath(p, true)
	return err == nil && parsed.Drive != "" && (filepath.IsAbs(p) || browsing && len(p) == 2)
}

type fileManagerDirListing struct {
	Side       string                 `json:"side"`
	DeviceID   string                 `json:"deviceId,omitempty"`
	Path       string                 `json:"path"`
	Parent     string                 `json:"parent"`
	QuickRoots []fileManagerQuickRoot `json:"quickRoots,omitempty"`
	Entries    []transfer.DirEntry    `json:"entries"`
	Truncated  bool                   `json:"truncated"`
}

type fileManagerResult struct {
	Op       string `json:"op"`
	DeviceID string `json:"deviceId,omitempty"`
	OK       bool   `json:"ok"`
	Message  string `json:"message"`
	Path     string `json:"path,omitempty"`
	Skipped  bool   `json:"skipped,omitempty"`
	Renamed  bool   `json:"renamed,omitempty"`
}

func parseFileManagerRequest(line []byte, op string) (desktopRequest, bool) {
	type header struct {
		Version int    `json:"v"`
		Op      string `json:"op"`
	}
	type peerHeader struct {
		header
		DeviceID string `json:"deviceId"`
	}
	validPeer := func(h peerHeader) bool {
		_, err := hex.DecodeString(h.DeviceID)
		return h.Version == 1 && h.Op == op && len(h.DeviceID) == 64 &&
			err == nil && strings.ToLower(h.DeviceID) == h.DeviceID
	}
	validPath := func(path string, allowEmpty bool) bool {
		return (allowEmpty || path != "") && len(path) <= 4096 && !strings.ContainsRune(path, 0)
	}
	validPaths := func(paths []string, local bool) bool {
		if len(paths) == 0 || len(paths) > fileManagerBatchLimit {
			return false
		}
		for _, p := range paths {
			if !validPath(p, false) || local && !validLocalFileManagerPath(p, false) {
				return false
			}
		}
		return true
	}
	f := new(fileManagerRequest)
	q := desktopRequest{Version: 1, Op: op, FileManager: f}
	switch op {
	case "file-manager-list-local":
		var wire struct {
			header
			Path string `json:"path"`
		}
		if decodeSettings(line, &wire, "path") != nil || wire.Version != 1 || wire.Op != op ||
			!validPath(wire.Path, true) || !validLocalFileManagerPath(wire.Path, true) {
			return desktopRequest{}, false
		}
		f.path = wire.Path
	case "file-manager-list-remote", "file-manager-mkdir":
		var wire struct {
			peerHeader
			Path string `json:"path"`
		}
		if decodeSettings(line, &wire, "path") != nil || !validPeer(wire.peerHeader) ||
			!validPath(wire.Path, op == "file-manager-list-remote") {
			return desktopRequest{}, false
		}
		q.DeviceID, f.path = wire.DeviceID, wire.Path
	case "file-manager-rename":
		var wire struct {
			peerHeader
			Path        string                  `json:"path"`
			Destination string                  `json:"destination"`
			Policy      transfer.ConflictPolicy `json:"conflictPolicy"`
		}
		if decodeSettings(line, &wire, "path", "destination", "conflictPolicy") != nil ||
			!validPeer(wire.peerHeader) || !validPath(wire.Path, false) || !validPath(wire.Destination, false) {
			return desktopRequest{}, false
		}
		q.DeviceID, f.path, f.destination, f.policy = wire.DeviceID, wire.Path, wire.Destination, wire.Policy
	case "file-manager-delete":
		var wire struct {
			peerHeader
			Path      string `json:"path"`
			Recursive bool   `json:"recursive"`
		}
		if decodeSettings(line, &wire, "path", "recursive") != nil || !validPeer(wire.peerHeader) || !validPath(wire.Path, false) {
			return desktopRequest{}, false
		}
		q.DeviceID, f.path, f.recursive = wire.DeviceID, wire.Path, wire.Recursive
	case "file-manager-upload":
		var wire struct {
			peerHeader
			Paths     []string                `json:"localPaths"`
			RemoteDir string                  `json:"remoteDir"`
			Policy    transfer.ConflictPolicy `json:"conflictPolicy"`
		}
		if decodeSettings(line, &wire, "localPaths", "remoteDir", "conflictPolicy") != nil ||
			!validPeer(wire.peerHeader) || !validPaths(wire.Paths, true) || !validPath(wire.RemoteDir, true) {
			return desktopRequest{}, false
		}
		q.DeviceID, f.paths, f.destination, f.policy = wire.DeviceID, wire.Paths, wire.RemoteDir, wire.Policy
	case "file-manager-download":
		var wire struct {
			peerHeader
			Paths    []string                `json:"remotePaths"`
			LocalDir string                  `json:"localDir"`
			Policy   transfer.ConflictPolicy `json:"conflictPolicy"`
		}
		if decodeSettings(line, &wire, "remotePaths", "localDir", "conflictPolicy") != nil ||
			!validPeer(wire.peerHeader) || !validPaths(wire.Paths, false) ||
			!validPath(wire.LocalDir, false) || !validLocalFileManagerPath(wire.LocalDir, false) {
			return desktopRequest{}, false
		}
		q.DeviceID, f.paths, f.destination, f.policy = wire.DeviceID, wire.Paths, wire.LocalDir, wire.Policy
	case "file-manager-task-action":
		var wire struct {
			peerHeader
			ID     uint64 `json:"transferId"`
			Action string `json:"action"`
		}
		if decodeSettings(line, &wire, "transferId", "action") != nil || !validPeer(wire.peerHeader) ||
			wire.ID == 0 || (wire.Action != "pause" && wire.Action != "resume" && wire.Action != "cancel") {
			return desktopRequest{}, false
		}
		q.DeviceID, f.id, f.action = wire.DeviceID, wire.ID, wire.Action
	case "file-manager-clear-tasks":
		var wire peerHeader
		if decodeQtJSON(line, &wire) != nil || !validPeer(wire) {
			return desktopRequest{}, false
		}
		q.DeviceID = wire.DeviceID
	default:
		return desktopRequest{}, false
	}
	return q, true
}

func (b *desktopBridge) fileManagerViewer(id string) (string, *sharingEpoch, bool) {
	if b.model == nil {
		return "", nil, false
	}
	b.model.mu.Lock()
	defer b.model.mu.Unlock()
	v := b.model.viewerForLocked(id)
	if id == "" {
		v = b.model.viewer
	}
	if v == nil || v.closing || !v.verified || v.readOnly || v.sharing == nil {
		return "", nil, false
	}
	connected := !v.reconnecting
	if v.qt != nil {
		connected = connected && v.qt.snapshot().State == "connected"
	}
	return v.peer, v.sharing, connected
}

func (b *desktopBridge) fileManagerSnapshot() *desktopFileManagerStatus {
	r := &desktopFileManagerStatus{Tasks: []fileManagerTask{}}
	peer, s, connected := b.fileManagerViewer(b.fileManagerPeer)
	if s == nil && b.fileManagerPeer != "" {
		b.fileManagerPeer = ""
		peer, s, connected = b.fileManagerViewer("")
	}
	if s != nil {
		r.DeviceID = peer
		r.Available = connected && s.fileManagerReady()
		if tasks := s.fileManagerTasks(); len(tasks) > 0 {
			r.Tasks = tasks
		}
	}
	return r
}

func (b *desktopBridge) handleFileManager(ctx context.Context, q desktopRequest) desktopReply {
	f := q.FileManager
	peer, session, connected := b.fileManagerViewer(q.DeviceID)
	code, message := "ok", ""
	var err error
	switch {
	case q.Op == "file-manager-list-local":
		code, message = b.startFileManagerJob(ctx, nil, q)
	case !connected || peer != q.DeviceID || !session.fileManagerReady():
		code, message = "file-manager-unavailable", "文件管理不可用，请检查连接和文件权限"
	default:
		b.fileManagerPeer = peer
		switch q.Op {
		case "file-manager-list-remote", "file-manager-mkdir", "file-manager-rename", "file-manager-delete":
			code, message = b.startFileManagerJob(ctx, session, q)
		case "file-manager-upload":
			err = session.enqueueFileManager("upload", f.paths, f.destination, f.policy)
		case "file-manager-download":
			err = session.enqueueFileManager("download", f.paths, f.destination, f.policy)
		case "file-manager-task-action":
			err = session.fileManagerTaskAction(f.id, f.action)
		case "file-manager-clear-tasks":
			session.clearFileManagerTasks()
		}
	}
	if err != nil {
		code, message = "file-manager-failed", desktopFileManagerError(err)
	}
	var reply desktopReply
	if b.model != nil {
		reply = b.modelReply(false, nil, code, message)
	} else {
		reply = idleDesktopReply(code, message)
	}
	reply.OK = code == "ok" || code == fileManagerPending
	if code != "ok" || reply.Code != "ok" {
		reply.Message = message
	}
	reply.Code = code
	return reply
}

// Directory requests run outside the serial JSONL loop. Each side has a
// separate ordered chain so local I/O cannot delay a remote directory request.
type fileManagerJob struct {
	ctx      context.Context
	cancel   context.CancelFunc
	session  *sharingEpoch
	finished chan struct{}
	result   fileManagerResult
	listing  *fileManagerDirListing
	reported bool
}

func (b *desktopBridge) startFileManagerJob(parent context.Context, session *sharingEpoch, q desktopRequest) (string, string) {
	if len(b.fileManagerJobs) == fileManagerJobLimit {
		return "file-manager-busy", "目录操作过多，请稍后重试"
	}
	ctx, cancel := context.WithTimeout(parent, fileManagerTimeout)
	job := &fileManagerJob{
		ctx: ctx, cancel: cancel, session: session, finished: make(chan struct{}),
		result: fileManagerResult{Op: q.Op, DeviceID: q.DeviceID},
	}
	previous := b.fileManagerTail[0]
	if session == nil {
		b.fileManagerTail[0] = job.finished
	} else {
		// Separate chains by sharing epoch, including across reconnects.
		previous = nil
		for _, queued := range b.fileManagerJobs {
			if queued.session == session {
				previous = queued.finished
			}
		}
	}
	b.fileManagerJobs = append(b.fileManagerJobs, job)
	go job.run(previous, q)
	return fileManagerPending, "正在处理文件操作…"
}

func (j *fileManagerJob) run(previous <-chan struct{}, q desktopRequest) {
	defer close(j.finished)
	if previous != nil {
		// Keep the chain ordered even when the queued operation expires.
		<-previous
	}
	if err := j.ctx.Err(); err != nil {
		j.result.Message = desktopFileManagerError(err)
		return
	}
	f := q.FileManager
	var err error
	switch q.Op {
	case "file-manager-list-local":
		j.listing, err = listLocalFileManagerDir(j.ctx, f.path)
	case "file-manager-list-remote":
		j.listing, err = listRemoteFileManagerDir(j.ctx, q.DeviceID, f.path, j.session.remoteFileRoots(), j.session.fileManagerDir)
	default:
		ops := map[string]transfer.DirOperation{
			"file-manager-mkdir": transfer.DirMkdir, "file-manager-rename": transfer.DirRename, "file-manager-delete": transfer.DirDelete,
		}
		var r transfer.DirResponse
		r, err = j.session.fileManagerDir(j.ctx, transfer.DirRequest{
			Op: ops[q.Op], Path: f.path, Destination: f.destination, ConflictPolicy: f.policy, Recursive: f.recursive,
		})
		if err == nil && r.Error != "" {
			err = r.Error
		}
		j.result.Path, j.result.Renamed, j.result.Skipped = r.Path, r.Renamed, r.Skipped
		if r.Skipped {
			j.result.Message = "目标已存在，已跳过"
		}
	}
	if err != nil {
		j.listing = nil
		j.result.Message = desktopFileManagerError(err)
	} else {
		j.result.OK = true
	}
}

func (b *desktopBridge) takeFileManagerResult(reply *desktopReply) {
	for i := 0; i < len(b.fileManagerJobs); {
		job := b.fileManagerJobs[i]
		select {
		case <-job.finished:
			job.cancel()
			b.fileManagerJobs = slices.Delete(b.fileManagerJobs, i, i+1)
			if job.reported {
				continue
			}
			result := job.result
			var listing *fileManagerDirListing
			peer, session, connected := b.fileManagerViewer(result.DeviceID)
			if job.session != nil && (!connected || job.session != session || result.DeviceID != peer || !session.fileManagerReady()) {
				result = fileManagerResult{Op: result.Op, DeviceID: result.DeviceID, Message: "文件管理连接已断开"}
			} else {
				listing = job.listing
			}
			reply.FileManagerDir, reply.FileManagerResult = listing, &result
			return
		default:
			if !job.reported && job.ctx.Err() != nil {
				job.reported = true
				reply.FileManagerResult = &fileManagerResult{
					Op: job.result.Op, DeviceID: job.result.DeviceID, Message: desktopFileManagerError(job.ctx.Err()),
				}
				return
			}
			i++
		}
	}
}

func listLocalFileManagerDir(ctx context.Context, p string) (*fileManagerDirListing, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, transfer.ErrDirIO
	}
	if p == "" {
		p = home
	}
	if !validLocalFileManagerPath(p, true) {
		return nil, transfer.ErrInvalidName
	}
	listing := &fileManagerDirListing{Side: "local", Path: p, Entries: []transfer.DirEntry{}, QuickRoots: profileQuickRoots(home)}
	if resolveLocalFileManagerRoots != nil {
		resolveLocalFileManagerRoots(listing.QuickRoots)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == transfer.Computer {
		listing.Entries, err = localFileManagerDrives()
		if err != nil {
			return nil, err
		}
		return listing, nil
	}
	if len(p) == 2 && p[1] == ':' {
		p = strings.ToUpper(p) + "\\"
	}
	p = filepath.Clean(p)
	listing.Path, listing.Parent = p, filepath.Dir(p)
	if listing.Parent == p {
		listing.Parent = transfer.Computer
	}
	dir, err := openLocalManagerDirectory(p)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	// Bound scans even when many entries are filtered. Leave ample room in the
	// bridge reply for the status snapshot and UTF-8 filenames.
	budget := 256 << 10
	scanned := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, entry := range batch {
			scanned++
			if scanned > transfer.MaxDirEntries {
				listing.Truncated = true
				break
			}
			if transfer.ValidateFileName(entry.Name()) != nil || strings.HasPrefix(strings.ToLower(entry.Name()), ".landremote-") {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				continue
			}
			row := transfer.DirEntry{
				Name: entry.Name(), IsDir: info.IsDir(), Size: info.Size(),
				ModTime: info.ModTime().UTC(), ReadOnly: info.Mode().Perm()&0222 == 0,
			}
			encoded, err := json.Marshal(row)
			if err != nil {
				return nil, err
			}
			budget -= len(encoded) + 1
			if len(listing.Entries) == fileManagerListLimit || budget < 0 {
				listing.Truncated = true
				break
			}
			listing.Entries = append(listing.Entries, row)
		}
		if listing.Truncated || errors.Is(err, io.EOF) {
			break
		}
	}
	slices.SortFunc(listing.Entries, func(a, b transfer.DirEntry) int { return strings.Compare(a.Name, b.Name) })
	return listing, nil
}

func listRemoteFileManagerDir(ctx context.Context, peer, p string, roots *fileManagerRoots, call func(context.Context, transfer.DirRequest) (transfer.DirResponse, error)) (*fileManagerDirListing, error) {
	listing := &fileManagerDirListing{Side: "remote", DeviceID: peer, Entries: []transfer.DirEntry{}}
	if roots != nil {
		listing.QuickRoots = roots.QuickRoots
		if p == "" {
			p = roots.Home
			if p == "" {
				p = transfer.Computer
			}
		}
		target, err := transfer.ParseManagerPath(p, true)
		if err != nil {
			return nil, err
		}
		p = target.String()
		if target.Drive != "" && target.Rel == "" {
			listing.Parent = transfer.Computer
		}
	}
	q := transfer.DirRequest{Op: transfer.DirList, Path: p}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q.Limit = min(transfer.MaxDirPageSize, fileManagerListLimit-len(listing.Entries))
		r, err := call(ctx, q)
		if err != nil {
			return nil, err
		}
		if r.Error != "" {
			return nil, r.Error
		}
		if len(r.Entries) > q.Limit || r.NextOffset != 0 && (r.NextOffset < q.Offset+len(r.Entries) || r.NextOffset <= q.Offset) {
			return nil, transfer.ErrInvalidRequest
		}
		listing.Entries = append(listing.Entries, r.Entries...)
		if r.NextOffset == 0 {
			break
		}
		if len(listing.Entries) == fileManagerListLimit {
			listing.Truncated = true
			break
		}
		q.Offset = r.NextOffset
	}
	// The peer has checked the original path. Normalize it only for display.
	listing.Path = path.Clean(strings.ReplaceAll(p, "\\", "/"))
	if listing.Path == "." {
		listing.Path = ""
	}
	if listing.Parent == "" {
		listing.Parent = path.Dir(listing.Path)
	}
	if listing.Parent == "." {
		listing.Parent = ""
	}
	return listing, nil
}

func desktopFileManagerError(err error) string {
	switch {
	case errors.Is(err, transfer.ErrPermissionDenied), errors.Is(err, os.ErrPermission), errors.Is(err, errSharingUnavailable):
		return "文件权限不足或连接已断开"
	case errors.Is(err, transfer.ErrPathOutsideRoot):
		return "路径不在允许访问的目录内"
	case errors.Is(err, transfer.ErrAlreadyExists), errors.Is(err, os.ErrExist):
		return "目标已存在"
	case errors.Is(err, transfer.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "找不到指定的文件或文件夹"
	case errors.Is(err, transfer.ErrNotEmpty):
		return "文件夹非空"
	case errors.Is(err, transfer.ErrInvalidName), errors.Is(err, transfer.ErrInvalidRequest):
		return "文件名或路径无效"
	case errors.Is(err, transfer.ErrLimitExceeded):
		return "文件数量或路径长度超出限制"
	case errors.Is(err, context.DeadlineExceeded):
		return "文件操作超时，请刷新后重试"
	case errors.Is(err, context.Canceled):
		return "文件操作已取消"
	default:
		return "无法完成文件操作，请刷新后重试"
	}
}
