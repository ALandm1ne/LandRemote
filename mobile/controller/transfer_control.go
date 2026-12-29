package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/pion/webrtc/v4"

	"landremote/internal/clientcore"
	"landremote/internal/transfer"
	"landremote/internal/viewerwire"
)

const (
	transferUnavailable = `{"ok":false,"error":"transfer_unavailable"}`
	transferTaskLimit   = 64
)

var errTransferCanceled = errors.New("transfer canceled")

type transferInfo struct {
	TaskID     string `json:"task_id"`
	Direction  string `json:"direction"`
	Name       string `json:"name"`
	RemotePath string `json:"remote_path"`
	LocalPath  string `json:"local_path"`
	TotalBytes int64  `json:"total_bytes"`
	DoneBytes  int64  `json:"done_bytes"`
	State      string `json:"state"`
	Error      string `json:"error"`
}

type transferTask struct {
	info   transferInfo
	policy transfer.ConflictPolicy
	wireID uint64
}

func (c *Client) transferRequest(cmd string, fields map[string]json.RawMessage) string {
	if cmd == "set_transfer_enabled" {
		var enabled *bool
		if len(fields) != 1 || json.Unmarshal(fields["enabled"], &enabled) != nil || enabled == nil {
			return invalid
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closing {
			return closed
		}
		if c.activePeer != "" || c.sink != nil || c.managing {
			return busy
		}
		c.nextTransfer = *enabled
		return success
	}

	var dir, taskID string
	var task *transferTask
	switch cmd {
	case "transfer_status":
		if len(fields) != 0 {
			return invalid
		}
	case "transfer_list_dir":
		args, ok := stringArgs(fields, "path")
		p, err := transfer.ParseManagerPath(args["path"], true)
		if !ok || err != nil {
			return invalid
		}
		dir = p.String()
	case "transfer_cancel":
		ids, ok := readIDs(fields, "task_id")
		if !ok {
			return invalid
		}
		taskID = decimal(ids[0])
	case "transfer_upload", "transfer_download":
		task = parseTransferTask(cmd, fields)
		if task == nil {
			return invalid
		}
	default:
		return invalid
	}

	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return closed
	}
	var files *transferControl
	if c.foreground && c.sink != nil && c.sink.control && !c.sink.stopped {
		files = c.sink.transfer
	}
	c.work.Add(1)
	c.mu.Unlock()
	defer c.work.Done()
	if cmd == "transfer_status" {
		return files.status()
	}
	if files == nil {
		return transferUnavailable
	}
	switch cmd {
	case "transfer_list_dir":
		return files.listDir(dir)
	case "transfer_cancel":
		return files.cancelTask(taskID)
	default:
		return files.enqueue(task)
	}
}

func parseTransferTask(cmd string, fields map[string]json.RawMessage) *transferTask {
	remoteKey := "remote_dir"
	if cmd == "transfer_download" {
		remoteKey = "remote_path"
	}
	args, ok := stringArgs(fields, "local_path", remoteKey, "conflict")
	local := args["local_path"]
	var policy transfer.ConflictPolicy
	if !ok || !filepath.IsAbs(local) || len(local) > 4096 || strings.IndexFunc(local, unicode.IsControl) >= 0 ||
		strings.HasSuffix(local, string(filepath.Separator)) || policy.UnmarshalText([]byte(args["conflict"])) != nil {
		return nil
	}
	_, name := filepath.Split(local)
	if transfer.ValidateFileName(name) != nil || strings.HasPrefix(strings.ToLower(name), ".landremote-") {
		return nil
	}
	upload := cmd == "transfer_upload"
	target, err := transfer.ParseManagerPath(args[remoteKey], upload)
	if err != nil {
		return nil
	}
	remote := target.String()
	if upload {
		remote = path.Join(remote, name)
		if _, err = transfer.ParseManagerPath(remote, false); err != nil {
			return nil
		}
	} else {
		// Leave space for the preparation nonce and largest possible wire ID.
		pull := transfer.ControlV2{Op: "pull", TransferID: 1 << 52, RemotePath: remote, ConflictPolicy: policy, Attempt: strings.Repeat("0", 32)}
		if raw, err := json.Marshal(pull); err != nil || len(raw) > transfer.MaxControlV2Bytes {
			return nil
		}
		name = path.Base(remote)
	}
	return &transferTask{policy: policy, info: transferInfo{
		Direction: strings.TrimPrefix(cmd, "transfer_"), Name: name,
		RemotePath: remote, LocalPath: filepath.Clean(local), State: "queued",
	}}
}

type transferChannel interface {
	Send([]byte) error
	SendText(string) error
	BufferedAmount() uint64
	SetBufferedAmountLowThreshold(uint64)
	OnBufferedAmountLow(func())
}

// One ordered stream per control session. No task or pending directory
// request is ever attached to a later peer or network approval.
type transferControl struct {
	ctx       context.Context
	stop      context.CancelFunc
	done      chan struct{}
	namespace string
	wake      chan struct{}

	mu                        sync.Mutex
	dc                        transferChannel
	bound                     func() bool
	available, multi, prepare bool
	listing                   *transferListing
	dirID                     uint64
	tasks                     []*transferTask
	active                    *transferStream
}

func newTransferControl(parent context.Context, namespace string) *transferControl {
	ctx, stop := context.WithCancel(parent)
	t := &transferControl{ctx: ctx, stop: stop, namespace: namespace, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	go t.run()
	return t
}

func (t *transferControl) close() {
	t.stop()
	<-t.done
}

// BindFileTransfer follows the signed Answer and the reciprocal input path
// proof. An Answer downgrade never opens DCEP. Losing this optional channel
// stops only its own work.
func (p *inputPeer) BindFileTransfer() error {
	t := p.transferControl
	if !p.fileTransfer || t == nil || !p.InputBound() {
		return clientcore.ErrNegotiation
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dc != nil || t.ctx.Err() != nil {
		return clientcore.ErrNegotiation
	}
	dc, err := p.pc.CreateDataChannel(transfer.ChannelLabelV2, nil)
	if err != nil {
		return err
	}
	t.dc = dc
	t.bound = func() bool { return p.InputBound() && p.channelBound(dc, transfer.ChannelLabelV2) }
	dc.OnClose(t.stop)
	dc.OnError(func(error) { t.stop() })
	dc.OnMessage(t.onMessage)
	return nil
}

func (t *transferControl) readyLocked() bool {
	return t.ctx.Err() == nil && t.available && t.dc != nil && t.bound()
}

func (t *transferControl) status() string {
	out := struct {
		OK        bool           `json:"ok"`
		Available bool           `json:"available"`
		Tasks     []transferInfo `json:"tasks"`
	}{OK: true, Tasks: []transferInfo{}}
	if t != nil {
		t.mu.Lock()
		out.Available = t.readyLocked()
		for _, task := range t.tasks {
			info := task.info
			if a := t.active; a != nil && a.task == task {
				a.progress(&info)
			}
			out.Tasks = append(out.Tasks, info)
		}
		t.mu.Unlock()
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// The wire ID identifies a checkpoint across reconnects. A native task ID
// identifies just one invocation, so a delayed cancel cannot stop a retry.
func (t *transferControl) checkpointID(task *transferTask) uint64 {
	i := task.info
	sum := sha256.Sum256([]byte(strings.Join([]string{t.namespace, i.Direction, i.LocalPath, i.RemotePath, task.policy.String()}, "\x00")))
	id := binary.BigEndian.Uint64(sum[:]) & ((1 << 52) - 2)
	if id == 0 {
		id = 2
	}
	if i.Direction == "upload" {
		id |= 1
	}
	return id
}

func (t *transferControl) enqueue(task *transferTask) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.readyLocked() {
		return transferUnavailable
	}
	if t.multi && (task.info.RemotePath == transfer.Computer || task.info.Direction == "upload" && path.Dir(task.info.RemotePath) == transfer.Computer) {
		return invalid
	}
	task.wireID = t.checkpointID(task)
	oldest := -1
	for i, prior := range t.tasks {
		if prior.info.State == "queued" || prior.info.State == "running" {
			if prior.wireID == task.wireID {
				return busy
			}
		} else if oldest < 0 {
			oldest = i
		}
	}
	if len(t.tasks) == transferTaskLimit {
		if oldest < 0 {
			return busy
		}
		t.tasks = append(t.tasks[:oldest], t.tasks[oldest+1:]...)
	}
	var b [8]byte
	rand.Read(b[:])
	task.info.TaskID = decimal(binary.BigEndian.Uint64(b[:]) | 1)
	t.tasks = append(t.tasks, task)
	select {
	case t.wake <- struct{}{}:
	default:
	}
	return `{"ok":true,"task_id":"` + task.info.TaskID + `"}`
}

func (t *transferControl) cancelTask(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, task := range t.tasks {
		if task.info.TaskID != id {
			continue
		}
		if task.info.State == "queued" {
			task.info.State = "canceled"
			return success
		}
		if a := t.active; a != nil && a.task == task {
			if a.sender != nil {
				a.sender.Cancel()
			}
			a.stop(errTransferCanceled)
			return success
		}
	}
	return `{"ok":false,"error":"task_not_found"}`
}

func (t *transferControl) run() {
	defer func() {
		t.mu.Lock()
		t.revokeLocked()
		t.mu.Unlock()
		close(t.done)
	}()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-t.wake:
		}
		for t.ctx.Err() == nil {
			t.mu.Lock()
			var next *transferTask
			for _, task := range t.tasks {
				if task.info.State == "queued" {
					next = task
					break
				}
			}
			if next == nil {
				t.mu.Unlock()
				break
			}
			if !t.readyLocked() {
				next.info.State, next.info.Error = "failed", "transfer_unavailable"
				t.mu.Unlock()
				continue
			}
			a := newTransferStream(t, next)
			t.active, next.info.State = a, "running"
			t.mu.Unlock()

			result, err := a.execute()
			t.mu.Lock()
			a.finish(result, err)
			t.active = nil
			t.mu.Unlock()
			a.stop(nil)
		}
	}
}

func (t *transferControl) control(c transfer.ControlV2) error {
	if t.ctx.Err() != nil || !t.bound() {
		return transfer.ErrPermissionDenied
	}
	b, err := json.Marshal(c)
	if err != nil || len(b) > transfer.MaxControlV2Bytes {
		return transfer.ErrLimitExceeded
	}
	return t.dc.SendText(string(b))
}

func (t *transferControl) revokeLocked() {
	t.available, t.multi = false, false
	t.cancelListingLocked()
	if t.active != nil {
		t.active.stop(transfer.ErrPermissionDenied)
	}
	for _, task := range t.tasks {
		if task.info.State == "queued" {
			task.info.State, task.info.Error = "failed", "transfer_unavailable"
		}
	}
}

func (t *transferControl) onMessage(m webrtc.DataChannelMessage) {
	if t.ctx.Err() != nil || !t.bound() {
		return
	}
	if m.IsString {
		var c transfer.ControlV2
		if len(m.Data) <= transfer.MaxControlV2Bytes && viewerwire.DecodeStrictJSON(m.Data, &c) == nil {
			t.onControl(c)
		}
		return
	}
	k, id, err := transfer.InspectV2(m.Data)
	if err != nil {
		return
	}
	if k == transfer.DirResponseFrame {
		t.directoryReply(m.Data)
		return
	}
	t.mu.Lock()
	a := t.active
	t.mu.Unlock()
	if a != nil && a.task.wireID == id && a.ctx.Err() == nil {
		a.receive(k, m.Data)
	}
}

func (t *transferControl) onControl(c transfer.ControlV2) {
	t.mu.Lock()
	var advertise bool
	a := t.active
	switch c.Op {
	case "availability":
		if !c.Available {
			t.revokeLocked()
		} else {
			advertise = !t.available && !t.prepare
			t.available = true
		}
	case "roots":
		t.multi = t.available && c.MultiDrive
	case "prepare_ack_v1", "prepare_progress_v1":
		if c.Op == "prepare_ack_v1" && c.TransferID == 0 && c.Attempt == "" && !c.Cancel && t.available {
			t.prepare = true
		} else if a != nil {
			a.preparation(c)
		}
	case "credit":
		if a != nil && a.sender != nil && a.task.wireID == c.ID {
			a.credit(c.Chunks)
		}
	}
	t.mu.Unlock()
	if advertise {
		_ = t.control(transfer.ControlV2{Op: "prepare_cap_v1"})
	}
}
