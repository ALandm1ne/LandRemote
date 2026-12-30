package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/diag"
	"landremote/internal/prefs"
	"landremote/internal/transfer"
)

// Desktop JSONL runs only over the parent GUI's inherited stdio. Unlike the
// read-only status pipe, it is NOT a public control listener. No cache, lease or
// new signaling connection is created for each poll.
type desktopRequest struct {
	Direction                string               `json:"-"`
	Group                    *desktopGroupRequest `json:"-"`
	assistTarget, assistCode string
	shortcuts                prefs.ViewerShortcuts
	ServiceAction            string `json:"-"`
	launch                   *qtViewerLaunch
	viewportEdit             *qtViewportEdit
	hostUpdate               *qtHostUpdateIntent
	PreflightID              string                 `json:"-"`
	UpdateRequestID          string                 `json:"-"`
	ReleaseID                string                 `json:"-"`
	DownloadID               string                 `json:"-"`
	Manual                   bool                   `json:"-"`
	UpdateSchema             int                    `json:"-"`
	UpdateResume             bool                   `json:"-"`
	Automation               updateAutomationChange `json:"-"`
	Pair                     *desktopPairRequest    `json:"-"`
	Diag                     *diagRequest           `json:"-"`
	FileManager              *fileManagerRequest    `json:"-"`

	Signal              *signalRequest     `json:"-"`
	OutputPresent       bool               `json:"-"`
	AudioOutputDeviceID string             `json:"-"`
	AllowDisconnect     bool               `json:"-"`
	ClientPID           uint32             `json:"-"`
	UpdateConfig        updateConfigChange `json:"-"`
	Enabled             bool               `json:"-"`
	MediaPrefs          peerMediaConfig    `json:"-"`
	Volume              int                `json:"-"`
	Visible             bool               `json:"-"`
	Paths               []string           `json:"paths,omitempty"`
	DestDir             string             `json:"destDir,omitempty"`
	Version             int                `json:"v"`
	Op                  string             `json:"op"`
	DeviceID            string             `json:"deviceId,omitempty"`
	SessionID           string             `json:"sessionId,omitempty"`
	Mode                string             `json:"mode,omitempty"`
	ReadOnly            bool               `json:"readOnly,omitempty"`
}
type desktopDevice struct {
	GroupAccess          bool            `json:"groupAccess,omitempty"`
	LastConnectedAt      int64           `json:"lastConnectedAt,omitempty"`
	LastRoute            string          `json:"lastRoute,omitempty"`
	LastRTTMs            int             `json:"lastRttMs,omitempty"`
	FirewallBlocked      bool            `json:"firewallBlocked,omitempty"`
	CanAttemptViewer     bool            `json:"canAttemptViewer,omitempty"`
	CanFileManager       bool            `json:"canFileManager"`
	SuperScreenOnConnect bool            `json:"superScreenOnConnect"`
	MediaPrefs           peerMediaConfig `json:"mediaPrefs"`
	statusDevice
	ClipboardSync bool `json:"clipboardSync"`
	FileTransfer  bool `json:"fileTransfer"`
	CanSendFiles  bool `json:"canSendFiles"`
}

// Qt v1 validates the exact key count inside mediaPrefs. Expose optional
// video intent alongside that object, where older shells ignore extra keys.
// An explicit false tells the editor this bridge supports HDR edits.
func (d desktopDevice) MarshalJSON() ([]byte, error) {
	type device desktopDevice
	codec, chroma := d.MediaPrefs.VideoCodec, d.MediaPrefs.Chroma444
	d.MediaPrefs.VideoCodec, d.MediaPrefs.Chroma444 = "", false
	return json.Marshal(struct {
		device
		VideoCodec string `json:"videoCodec,omitempty"`
		Chroma444  bool   `json:"chroma444,omitempty"`
		HDR        bool   `json:"hdr"`
	}{device(d), codec, chroma, d.MediaPrefs.HDR})
}

type desktopReply struct {
	Controllers     []desktopController   `json:"controllers"`
	ActiveInbound   *desktopActiveInbound `json:"activeInbound,omitempty"`
	Group           *desktopGroupView     `json:"group,omitempty"`
	SecretKey       string                `json:"secretKey,omitempty"`
	VaultJSON       string                `json:"vaultJson,omitempty"`
	Assist          *desktopAssistState   `json:"assist,omitempty"`
	ViewerShortcuts prefs.ViewerShortcuts `json:"viewerShortcuts"`
	CacheInfo       *cacheInfo            `json:"cacheInfo,omitempty"`
	Firewall        *firewallHealth       `json:"firewall,omitempty"`
	desktopPolicyStatus
	ViewportState     *qtViewportStateMsg       `json:"viewportState,omitempty"`
	UpdateReceipt     *updateReceipt            `json:"updateReceipt,omitempty"`
	PairState         *desktopPairState         `json:"pairState,omitempty"`
	DiagPending       bool                      `json:"diagPending,omitempty"`
	DiagUploadError   string                    `json:"diagUploadError,omitempty"`
	DiagConfig        *diagPublicConfig         `json:"diagConfig,omitempty"`
	DiagExport        *diag.Result              `json:"diagExport,omitempty"`
	DiagUpload        *diag.UploadResult        `json:"diagUpload,omitempty"`
	FileManager       *desktopFileManagerStatus `json:"fileManager,omitempty"`
	FileManagerDir    *fileManagerDirListing    `json:"fileManagerDir,omitempty"`
	FileManagerResult *fileManagerResult        `json:"fileManagerResult,omitempty"`

	Signal                *signalSummary          `json:"signal,omitempty"`
	SignalConfig          *signalPublicConfig     `json:"signalConfig,omitempty"`
	SignalPreview         *signalPublicConfig     `json:"signalPreview,omitempty"`
	SignalExport          string                  `json:"signalExport,omitempty"`
	ExperimentalFeatures  bool                    `json:"experimentalFeatures"`
	AudioOutputDeviceID   string                  `json:"audioOutputDeviceId"`
	AudioOutputsSupported bool                    `json:"audioOutputsSupported"`
	AudioOutputs          []audioOutput           `json:"audioOutputs"`
	AudioOutputError      string                  `json:"audioOutputError,omitempty"`
	AudioOutputState      audioOutputState        `json:"audioOutputState"`
	HostAudio             *hostAudioStatus        `json:"hostAudio,omitempty"`
	Mode                  string                  `json:"mode"`
	ControllerAvailable   bool                    `json:"controllerAvailable"`
	HostObservable        bool                    `json:"hostObservable"`
	HostManageable        bool                    `json:"hostManageable"`
	HostClipboardAllowed  bool                    `json:"hostClipboardAllowed"`
	AppVersion            string                  `json:"appVersion"`
	AppCommit             string                  `json:"appCommit"`
	ServiceInstalled      bool                    `json:"serviceInstalled"`
	ServiceRunning        bool                    `json:"serviceRunning"`
	ServiceStartFailed    bool                    `json:"serviceStartFailed,omitempty"`
	RestartBridge         bool                    `json:"restartBridge,omitempty"`
	Update                desktopUpdateStatus     `json:"update"`
	UpdatePreflight       *desktopUpdatePreflight `json:"updatePreflight,omitempty"`
	AudioVolume           int                     `json:"audioVolume"`
	HudVisible            bool                    `json:"hudVisible"`
	ViewerSession         *qtViewerSession        `json:"viewerSession,omitempty"`
	ViewerSessions        []qtViewerSession       `json:"viewerSessions,omitzero"`
	Transfer              *viewerTransferStatus   `json:"transfer,omitempty"`
	AudioMuted            bool                    `json:"audioMuted"`
	Version               int                     `json:"v"`
	OK                    bool                    `json:"ok"`
	Code                  string                  `json:"code"`
	Devices               []desktopDevice         `json:"devices"`
	Host                  string                  `json:"host"`
	Message               string                  `json:"message"`
	CanDisconnect         bool                    `json:"canDisconnect"` // incoming control, never a remote machine command
	ControlPolicy         string                  `json:"controlPolicy"` // local policy for remote control, not a grant for the active session
	CloseMode             string                  `json:"closeMode"`
	CloseModeConfigured   bool                    `json:"closeModeConfigured"`
	ThemeMode             string                  `json:"themeMode"`
}

func idleDesktopReply(code, msg string) desktopReply {
	return desktopReply{ViewerShortcuts: prefs.DefaultViewerShortcuts(), AudioOutputs: []audioOutput{}, AudioOutputState: audioOutputState{Status: "unsupported"}, Mode: "resident-in-use", HostClipboardAllowed: true, ThemeMode: "light", AudioVolume: 100, HudVisible: true, Version: 1, OK: code == "ok", Code: code, Devices: []desktopDevice{}, Host: "离线", Message: msg, ControlPolicy: "unavailable", CloseMode: "exit"}
}

func parseDesktopRequest(line []byte) (desktopRequest, bool) {
	var q desktopRequest
	var header struct {
		Op string `json:"op"`
	}
	// Reject duplicate keys and malformed Unicode before selecting a handler.
	if len(line)+1 >= 65536 || jsonv2.Unmarshal(line, &header) != nil {
		return q, false
	}
	switch header.Op {
	case "stop-viewer", "set-focused-viewer", "reveal":
		fields, err := qtFields(line, "v", "op", "deviceId", "sessionId")
		if err != nil || decodeQtJSON(line, &q) != nil || q.Version != 1 {
			return desktopRequest{}, false
		}
		if fields["sessionId"] != nil && (!cacheHex(q.SessionID, 32) || q.DeviceID == "") {
			return desktopRequest{}, false
		}
		if q.DeviceID == "" {
			// An omitted stop target is the legacy stop-all. An explicit
			// empty focus target revokes ownership on application blur.
			return q, q.Op == "stop-viewer" && fields["deviceId"] == nil ||
				q.Op == "set-focused-viewer" && fields["deviceId"] != nil
		}
		return q, cacheHex(q.DeviceID, 64)
	case "assist-set-enabled", "assist-refresh-code", "assist-set-refresh-policy", "assist-connect",
		"assist-disconnect-outbound", "assist-set-inbound-control", "assist-disconnect-inbound", "assist-remove-recent", "assist-clear-recent":
		return parseDesktopAssist(line, header.Op)
	case "request_host_update":
		intent, err := decodeHostUpdateIntent(line)
		return desktopRequest{Version: 1, Op: header.Op, hostUpdate: &intent}, err == nil
	case "get-cache-info", "clear-cache", "get-firewall-status", "repair-firewall":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
		}
		if _, err := qtFields(line, "v", "op"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op}, true
	case "manage-service":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			Action  string `json:"action"`
		}
		if _, err := qtFields(line, "v", "op", "action"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		switch msg.Action {
		case "install", "start", "restart", "stop", "uninstall":
			return desktopRequest{Version: 1, Op: msg.Op, ServiceAction: msg.Action}, true
		}
		return q, false
	case "viewport.update":
		edit, err := decodeQtViewportEdit(line, viewportScopeGlobal)
		return desktopRequest{Version: 1, Op: header.Op, viewportEdit: &edit}, err == nil
	case "request-operator":
		fields, err := qtFields(line, "v", "op")
		ok := err == nil && len(fields) == 2 && decodeQtJSON(line, &q) == nil && q.Version == 1
		return q, ok
	case "start-pair", "cancel-pair", "reset-pair", "confirm-pair":
		return parseDesktopPair(line, header.Op)
	case "group-create", "group-join", "group-add-member", "group-change-member", "group-remove-member",
		"group-export-vault", "group-change-passphrase", "group-revoke-admin", "group-sync-now":
		return parseDesktopGroup(line, header.Op)
	case "unpair-device", "host-block-controller", "host-unblock-controller", "clear-all-peers", "reset-local-identity":
		return parsePeerManageRequest(line, header.Op)
	case "get-diag-config", "set-diag-config", "export-diag", "upload-diag", "reveal-path":
		return parseDiagRequest(line)
	case "file-manager-list-local", "file-manager-list-remote", "file-manager-mkdir",
		"file-manager-rename", "file-manager-delete", "file-manager-upload", "file-manager-download",
		"file-manager-task-action", "file-manager-clear-tasks":
		return parseFileManagerRequest(line, header.Op)
	case "get-signal-config", "set-signal-config", "preview-signal-import", "export-signal-config", "probe-signal", "cancel-signal-probe", "signal-probe-status":
		return parseSignalRequest(line)
	case "snapshot", "set-update-automation", "set-update-config", "prepare-update", "apply-update", "probe-update-sources", "download-update", "cancel-update", "check-update":
		return parseDesktopUpdate(line, header.Op)
	case "list-audio-outputs", "set-audio-output", "set-host-clipboard-allowed", "set-super-screen-on-connect", "set-media-prefs", "set-audio-volume", "set-hud-visible", "set-experimental-features", "set-viewer-shortcuts", "set-theme-mode", "set-close-mode":
		return parseDesktopSettings(line, header.Op)
	}
	wire := struct {
		*desktopRequest
		ReadOnly json.RawMessage `json:"readOnly"`
	}{desktopRequest: &q}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if dec.Decode(&wire) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || q.Version != 1 || q.SessionID != "" {
		return q, false
	}
	if wire.ReadOnly != nil {
		if q.Op != "start" || (string(wire.ReadOnly) != "true" && string(wire.ReadOnly) != "false") {
			return q, false
		}
		q.ReadOnly = string(wire.ReadOnly) == "true"
	}
	if q.Op != "send-files" && (q.Paths != nil || q.DestDir != "") {
		return q, false
	}
	validPeer := func() bool {
		_, e := hex.DecodeString(q.DeviceID)
		return len(q.DeviceID) == 64 && e == nil && strings.ToLower(q.DeviceID) == q.DeviceID
	}
	switch q.Op {
	case "set-clipboard-sync", "set-file-transfer":
		return q, validPeer() && (q.Mode == "on" || q.Mode == "off")
	case "send-files":
		if !validPeer() || q.Mode != "" || len(q.Paths) == 0 || len(q.Paths) > transfer.MaxFilesPerOffer || len(q.DestDir) > 4096 {
			return q, false
		}
		for _, p := range q.Paths {
			if p == "" || strings.ContainsRune(p, 0) {
				return q, false
			}
		}
		return q, true
	case "cancel-transfer":
		return q, q.Mode == "" && (q.DeviceID == "" || validPeer())
	case "start":
		return q, q.Mode == "" && validPeer()
	case "set-audio-mute":
		return q, q.DeviceID == "" && (q.Mode == "muted" || q.Mode == "unmuted")
	case "set-close":
		return q, q.DeviceID == "" && (q.Mode == "hide" || q.Mode == "exit")
	case "set-control":
		return q, q.DeviceID == "" && (q.Mode == "allowed" || q.Mode == "read-only")
	case "refresh", "disconnect", "quit":
		return q, q.Mode == "" && q.DeviceID == ""
	default:
		return q, false
	}
}

func parseDesktopSettings(line []byte, op string) (desktopRequest, bool) {
	type envelope struct {
		Version int    `json:"v"`
		Op      string `json:"op"`
	}
	q := desktopRequest{Version: 1, Op: op}
	switch op {
	case "list-audio-outputs", "set-audio-output", "set-media-prefs", "set-audio-volume":
		return parseDesktopMedia(line, op)
	case "set-host-clipboard-allowed", "set-experimental-features":
		var msg struct {
			envelope
			Enabled *bool `json:"enabled"`
		}
		if decodeSettings(line, &msg, "enabled") != nil || msg.Version != 1 || msg.Enabled == nil {
			return q, false
		}
		q.Enabled = *msg.Enabled
	case "set-viewer-shortcuts":
		type wireShortcuts prefs.ViewerShortcuts
		var msg struct {
			envelope
			Shortcuts wireShortcuts `json:"viewerShortcuts"`
		}
		fields, err := qtFields(line, "v", "op", "viewerShortcuts")
		if err != nil {
			return q, false
		}
		if _, err := qtFields(fields["viewerShortcuts"], "fullscreen", "mute", "sas"); err != nil ||
			decodeSettings(line, &msg, "viewerShortcuts") != nil || msg.Version != 1 {
			return q, false
		}
		q.shortcuts = prefs.ViewerShortcuts(msg.Shortcuts)
		return q, q.shortcuts.Validate() == nil
	case "set-theme-mode", "set-close-mode":
		var msg struct {
			envelope
			Mode string `json:"mode"`
		}
		if decodeSettings(line, &msg, "mode") != nil || msg.Version != 1 {
			return q, false
		}
		q.Mode = msg.Mode
		if op == "set-theme-mode" {
			return q, q.Mode == "light" || q.Mode == "dark"
		}
		return q, q.Mode == "hide" || q.Mode == "exit" || q.Mode == "ask"
	case "set-super-screen-on-connect":
		var msg struct {
			envelope
			Peer    string `json:"peer"`
			Enabled bool   `json:"enabled"`
		}
		if decodeSettings(line, &msg, "peer", "enabled") != nil || msg.Version != 1 {
			return q, false
		}
		q.DeviceID, q.Enabled = msg.Peer, msg.Enabled
		_, err := hex.DecodeString(msg.Peer)
		return q, err == nil && len(msg.Peer) == 64 && strings.ToLower(msg.Peer) == msg.Peer
	case "set-hud-visible":
		var msg struct {
			envelope
			Visible bool `json:"visible"`
		}
		if decodeSettings(line, &msg, "visible") != nil || msg.Version != 1 {
			return q, false
		}
		q.Visible = msg.Visible
	}
	return q, true
}

func serveDesktopRequests(ctx context.Context, in io.ReadCloser, out io.Writer, handle func(desktopRequest) desktopReply) error {
	// The opt-in travels with QProcess creation, never in a viewer request.
	// Older shells still get the original descriptor and Hello contract.
	var launch *qtViewerLaunch
	if raw, enhanced := os.LookupEnv("LANDREMOTE_LEGACY_VIEWPORT"); enhanced || len(os.Args) > 1 && os.Args[1] == "desktop-bridge" {
		parent, err := pinQtParent()
		if err != nil && enhanced {
			return err
		}
		if parent != nil {
			defer parent.close()
		}
		launch = &qtViewerLaunch{parent: parent, legacy: raw, enhanced: enhanced}
	}
	// EOF is the GUI lifetime lease, including a crashed GUI. Cancellation also
	// wakes a bridge blocked waiting for the next line on its owned input pipe.
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	defer stop()
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 4096), 65536)
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		q, valid := parseDesktopRequest(lines.Bytes())
		clear(lines.Bytes())
		reply := idleDesktopReply("bad-request", "请求格式或协议版本不受支持")
		if valid {
			q.launch = launch
			reply = handle(q)
		} else if q.Op == "set-viewer-shortcuts" {
			if err := q.shortcuts.Validate(); err != nil {
				reply.Message = err.Error()
			}
		}
		frame, err := json.Marshal(reply)
		if err != nil {
			return errors.New("invalid desktop reply")
		}
		if len(frame)+1 > 1<<20 {
			clear(frame)
			reduced := idleDesktopReply("reply-too-large", "工作台状态超出大小限制")
			reduced.desktopPolicyStatus, reduced.Mode = reply.desktopPolicyStatus, reply.Mode
			reduced.HostClipboardAllowed = false
			reduced.Assist = reply.Assist
			if q.Group != nil && reply.OK {
				reduced.OK, reduced.Code, reduced.Message = true, "ok", reply.Message
				reduced.Update, reduced.AppVersion = reply.Update, reply.AppVersion
				reduced.SecretKey, reduced.VaultJSON = reply.SecretKey, reply.VaultJSON
			}
			frame, err = json.Marshal(reduced)
			if err != nil || len(frame)+1 > 1<<20 {
				return errors.New("invalid desktop reply")
			}
		}
		frame = append(frame, '\n')
		n, err := out.Write(frame)
		clear(frame)
		if err != nil || n != len(frame) {
			return errors.New("desktop UI disconnected")
		}
		if reply.RestartBridge || valid && q.Op == "quit" {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if lines.Err() != nil {
		return errors.New("desktop request stream closed or exceeds limit")
	}
	return nil
}

// Track only the parent-owned runtime. A different Win32/Qt resident is never
// told to show, quit, disconnect or yield its authenticated identity.
func runDesktopBridge(ctx context.Context, o residentOptions, in io.ReadCloser, out io.Writer) error {
	if runtime.GOOS != "windows" {
		return errors.New("desktop bridge currently requires Windows")
	}
	if !standaloneDomain() {
		return errManagedUnavailable
	}
	// SCM can already own startup while its worker has yet to create the mutex.
	if dial := desktopWorker(o.dir); dial != nil {
		b := newServiceBridge(ctx, o, dial)
		defer b.Close()
		return serveDesktopRequests(ctx, in, out, func(q desktopRequest) desktopReply { return b.handle(ctx, q) })
	}
	release, busy, err := residentLock(o.dir, false)
	if err != nil {
		return err
	}
	if busy {
		b := desktopBridge{dir: o.dir, updater: newAppUpdater(ctx, o.dir), residentActive: func() sessionActivity { return queryResidentActive(ctx, o.dir) }}
		defer b.Close()
		return serveDesktopRequests(ctx, in, out, func(q desktopRequest) desktopReply { return b.handle(ctx, q) })
	}
	release = sync.OnceFunc(release)
	defer release()
	// Endpoints must not appear in UI diagnostics.
	o.redact = true
	o.disableInboundHost = !testing.Testing()
	o.hostControlsAvailable = parentHostControlsAvailable()
	m, err := newTrayModel(ctx, o)
	if err != nil {
		return err
	}
	m.qtViewers = true
	return serveDesktopModelWithLock(ctx, m, in, out, release)
}

func serveDesktopModel(ctx context.Context, m *trayModel, in io.ReadCloser, out io.Writer) error {
	return serveDesktopModelWithLock(ctx, m, in, out, func() {})
}

// Release all three resident resources before a service can claim this identity.
func serveDesktopModelWithLock(ctx context.Context, m *trayModel, in io.ReadCloser, out io.Writer, unlock func()) error {
	o := m.o
	stopStatus, err := serveResidentStatus(ctx, o.dir, m.tracker)
	if err != nil {
		m.close()
		return err
	}
	b := desktopBridge{dir: o.dir, model: m, updater: newAppUpdater(ctx, o.dir)}
	b.releaseResident = sync.OnceFunc(func() {
		b.Close()
		m.close()
		stopStatus()
		unlock()
	})
	defer b.releaseResident()
	return serveDesktopRequests(ctx, in, out, func(q desktopRequest) desktopReply {
		if q.Op == "quit" {
			b.releaseResident()
		}
		return b.handle(ctx, q)
	})
}

type desktopBridge struct {
	assist           *assistRuntime
	assistClosed     bool
	launch           *qtViewerLaunch
	viewport         *viewportService
	managed          *managedBackend
	install          installControl
	updateNegotiated bool
	diagJob          *diagJob
	lastDiag         diagExport
	fileManagerJobs  []*fileManagerJob
	fileManagerPeer  string
	fileManagerTail  [2]<-chan struct{}

	signal             desktopSignal
	outputs            outputCache
	worker             *workbenchBackend
	model              *trayModel
	dir                string
	updater            *appUpdater
	supervisor         updateSupervisor
	residentActive     func() sessionActivity
	releaseResident    func()
	releaseUpdate      func()
	guard              func(string) (func(), sessionActivity)
	serviceStatus      func() (bool, bool)
	serviceChecked     time.Time
	installed, running bool
}

// The bridge processes JSONL serially. Update workers publish snapshots independently.
var desktopServiceStatus = func() (bool, bool) { return false, false }
var queryResidentActive = func(context.Context, string) sessionActivity { return sessionUnknown }

var errServiceCancelled = errors.New("service elevation cancelled")
var runElevatedServiceAction = elevateServiceAction

func (b *desktopBridge) refreshServiceStatus() {
	status := b.serviceStatus
	if status == nil {
		status = desktopServiceStatus
	}
	b.installed, b.running = status()
	b.serviceChecked = time.Now()
}

func (u *appUpdater) Active() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.busyLocked() || u.automationAdmitting || u.probes.cancel != nil || u.pending || u.stopping != [2]int{}
}

func (b *desktopBridge) activeSessionForServiceChange() bool {
	if m := b.model; m != nil {
		m.mu.Lock()
		busy := m.hasOutboundLocked() || m.assistInbound || m.pairing || m.maintenance
		if backend := m.backendLocked(); !busy && backend != nil {
			s := backend.observation()
			busy = s != nil && (s.Busy || s.SessionBusy || s.ActiveSessions > 0)
		}
		m.mu.Unlock()
		if busy {
			return true
		}
	}
	return b.residentActive != nil && b.residentActive() == sessionActive
}

func serviceActionAllowed(action string, installed, running bool) bool {
	switch action {
	case "install":
		return !installed
	case "start":
		return installed && !running
	case "stop", "restart":
		return installed && running
	case "uninstall":
		return installed
	}
	return false
}

// As with signal commands, this reply only updates metadata. In particular,
// a busy refusal must not replace an open viewer's snapshot.
func (b *desktopBridge) manageService(ctx context.Context, action string) desktopReply {
	b.refreshServiceStatus()
	reply := idleDesktopReply("busy", "请先结束当前远控会话或等待更新完成后再操作后台服务。")
	reply.ServiceInstalled, reply.ServiceRunning = b.installed, b.running
	if b.activeSessionForServiceChange() || b.updater != nil && b.updater.Active() {
		return reply
	}
	if !serviceActionAllowed(action, b.installed, b.running) {
		reply.Code, reply.Message = "service-state", "系统服务状态已变化，请确认后重试。"
		return reply
	}
	if action == "restart" && b.worker != nil {
		switch b.worker.operate(ctx, "reload-worker").Code {
		case "ok":
			b.worker.latest = nil
			b.signal.pendingReload, b.signal.awaitingWorker = false, true
			reply.OK, reply.Code, reply.Message = true, "ok", "后台服务正在重新上线…"
			return reply
		case "service-unavailable":
			// Only an unavailable pipe warrants an elevated SCM recovery.
		default:
			return reply
		}
	}
	starting := action == "install" || action == "start" || action == "restart" && b.worker == nil
	if starting && b.model == nil && b.worker == nil && b.residentActive != nil {
		// This read-only window cannot release another resident's mutex.
		reply.Message = "请先退出正在驻留的另一个 LandRemote 实例。"
		return reply
	}
	// Keep maintenance and new sessions out while the UAC prompt is open.
	admit, err := acquireSessionAdmission(b.dir)
	if err != nil {
		return reply
	}
	defer admit()
	release, err := acquireExclusiveSessionGuard(b.dir)
	if err != nil {
		return reply
	}
	defer release()
	if starting && b.worker == nil && b.releaseResident != nil {
		b.releaseResident()
		reply.RestartBridge = true
	}
	startedAt := time.Now()
	err = runElevatedServiceAction(ctx, action, b.dir)
	b.refreshServiceStatus()
	reply.ServiceInstalled, reply.ServiceRunning = b.installed, b.running
	if !starting && b.worker != nil && !b.running {
		reply.RestartBridge = true
	}
	switch {
	case errors.Is(err, errServiceCancelled):
		reply.Code, reply.Message = "cancelled", "已取消管理员授权。"
	case err != nil:
		reply.Code, reply.Message = "service-error", "系统服务操作未完成，请确认管理员权限且服务未被系统禁用。"
	default:
		reply.OK, reply.Code, reply.Message = true, "ok", "系统服务操作已完成。"
		if action == "start" || action == "restart" {
			clearPriorWorkerStartupError(b.dir, startedAt)
		} else if action == "stop" || action == "uninstall" {
			clearWorkerStartupError(b.dir)
		}
	}
	return reply
}

func (b *desktopBridge) Close() {
	b.closeAssist()
	if b.diagJob != nil {
		b.diagJob.cancel()
		select {
		case <-b.diagJob.done:
		case <-time.After(2 * time.Second):
		}
		b.diagJob = nil
	}
	for _, job := range b.fileManagerJobs {
		job.cancel()
	}
	b.signal.stop()
	// A cancelled install can still need the live backend to abort maintenance.
	if b.updater != nil {
		b.updater.Close()
	}
	if (b.worker != nil || b.managed != nil) && b.model != nil {
		b.model.close()
	}
	if b.releaseUpdate != nil {
		b.releaseUpdate()
		b.releaseUpdate = nil
	}
}

func (b *desktopBridge) updateUI(edit func(*controllerUIConfig)) error {
	if b.model != nil {
		return b.model.updateUI(edit)
	}
	_, err := updateControllerUI(b.dir, edit)
	return err
}

func (b *desktopBridge) setCloseMode(mode string) error {
	previous, err := managerCloseSetting(b.dir)
	if err != nil {
		return err
	}
	want := hideManager
	if mode == "exit" {
		want = quitManager
	}
	if err := setManagerCloseSetting(b.dir, want); err != nil {
		return err
	}
	err = b.updateUI(func(c *controllerUIConfig) { c.CloseModeConfigured = mode != "ask" })
	if err != nil && previous != want {
		// Keep the legacy marker consistent if the JSON write failed.
		return errors.Join(err, setManagerCloseSetting(b.dir, previous))
	}
	return err
}

func (b *desktopBridge) handleUIPreference(q desktopRequest) (bool, error) {
	switch q.Op {
	case "set-host-clipboard-allowed":
		return true, setHostClipboardAllowed(b.dir, q.Enabled)
	case "set-viewer-shortcuts":
		if err := q.shortcuts.Validate(); err != nil {
			return true, err
		}
		return true, b.updateUI(func(c *controllerUIConfig) { c.ViewerShortcuts = q.shortcuts })
	case "set-theme-mode":
		return true, b.updateUI(func(c *controllerUIConfig) { c.ThemeMode = q.Mode })
	case "set-close-mode":
		return true, b.setCloseMode(q.Mode)
	case "set-experimental-features":
		return true, b.updateUI(func(c *controllerUIConfig) { c.ExperimentalFeatures = q.Enabled })
	case "set-hud-visible":
		return true, b.updateUI(func(c *controllerUIConfig) { c.HudVisible = q.Visible })
	default:
		return b.handleAudioPreference(q)
	}
}

// Another desktop window can change either preference file between polls.
func (b *desktopBridge) readUI(reply *desktopReply) error {
	ui, uiErr := loadControllerUIConfig(b.dir)
	reply.ThemeMode, reply.CloseModeConfigured = ui.ThemeMode, ui.CloseModeConfigured
	reply.ViewerShortcuts = ui.ViewerShortcuts
	reply.ExperimentalFeatures = ui.ExperimentalFeatures
	reply.HudVisible = ui.HudVisible
	b.readAudioOutputs(reply, ui)
	closeMode, closeErr := managerCloseSetting(b.dir)
	reply.CloseMode = "hide"
	if closeMode == quitManager {
		reply.CloseMode = "exit"
	}
	// Policy read failures veto sharing. Keep the workbench available for repair.
	reply.HostClipboardAllowed = false
	if b.dir != "" && b.managed == nil {
		reply.HostClipboardAllowed, _ = readHostClipboardAllowed(b.dir)
	}
	return errors.Join(uiErr, closeErr)
}

func (b *desktopBridge) handle(ctx context.Context, q desktopRequest) (reply desktopReply) {
	defer func() {
		b.projectAssist(q.Op, &reply)
		if q.Op == "snapshot" || q.Op == "refresh" || q.Group != nil || q.Op == "unpair-device" ||
			q.Op == "host-block-controller" || q.Op == "host-unblock-controller" || q.Op == "clear-all-peers" {
			b.projectControllers(&reply)
			b.projectGroup(&reply)
		}
	}()
	if q.launch != nil && b.launch == nil {
		if err := b.bindQtLaunch(q.launch); err != nil {
			return idleDesktopReply("setting-failed", "无法验证查看器启动设置")
		}
	}
	if b.launch != nil && (b.launch.enhanced || q.Op == "start" || q.Op == "assist-connect") && !b.launch.parent.live() {
		b.closeAssist()
		return idleDesktopReply("identity-changed", "无法验证工作台进程")
	}
	if q.Op == "request_host_update" {
		return b.requestViewerHostUpdate(q.hostUpdate)
	}
	if b.managed != nil {
		// Reuse the managed observation and identity fence for global edits
		// without consuming asynchronous results reserved for a real poll.
		request := q
		if q.viewportEdit != nil {
			request.Op = "refresh"
		}
		reply = b.handleManaged(ctx, request)
		if !reply.ControllerAvailable {
			return reply
		}
	} else {
		reply = b.handleStandalone(ctx, q)
		reply.desktopPolicyStatus = standalonePolicy(reply)
		reply.RecoveryRequired = b.b2RecoveryRequired()
	}
	if q.Op == "snapshot" || q.viewportEdit != nil {
		b.projectViewport(ctx, q.viewportEdit, &reply)
	}
	return reply
}

func (b *desktopBridge) handleStandalone(ctx context.Context, q desktopRequest) desktopReply {
	if q.Op == "confirm-pair" || q.Op == "request-operator" {
		return idleDesktopReply("bad-request", "此操作仅适用于托管安装")
	}
	if b.dir == "" && b.model != nil {
		b.dir = b.model.o.dir
	}
	if strings.HasPrefix(q.Op, "assist-") || q.Op == "stop-viewer" && q.DeviceID == "" && b.assist != nil && b.assist.hasViewer() {
		return b.handleAssist(q)
	}
	if q.Diag != nil {
		return b.handleDiag(ctx, *q.Diag)
	}
	if q.Signal != nil {
		return b.handleSignal(ctx, *q.Signal)
	}
	// A local mute command must not wait on the host, enumeration or a settings read.
	var localMute *audioControl
	if q.Op == "set-audio-mute" && b.model != nil {
		b.model.mu.Lock()
		localMute = b.model.audioLocked()
		localMute.setMuted(q.Mode == "muted")
		for _, v := range b.model.viewers {
			if v.focusManaged && v.playback != nil {
				v.playback.setVolume(b.model.volumeLocked(v))
			}
		}
		b.model.mu.Unlock()
	}
	var uiOp bool
	var saveErr error
	if q.Op == "set-audio-volume" || q.Op == "set-audio-output" {
		uiOp, saveErr = b.handleUIPreference(q)
	}
	if q.Op == "get-cache-info" || q.Op == "clear-cache" {
		return b.handleCache(ctx, q.Op == "clear-cache")
	}
	if q.Op == "get-firewall-status" || q.Op == "repair-firewall" {
		return b.handleFirewall(ctx, q.Op == "repair-firewall")
	}
	if q.Op == "manage-service" {
		return b.manageService(ctx, q.ServiceAction)
	}
	if time.Since(b.serviceChecked) >= 2*time.Second {
		b.refreshServiceStatus()
	}
	var reply desktopReply
	updateOp, projectUpdate := b.beginDesktopUpdate(ctx, q)
	workerCode := "ok"
	// Preflight and apply already queried maintenance. A presentation-only
	// poll here can also starve pending automation controls during shutdown.
	localViewerOp := q.Op == "stop-viewer" || q.Op == "set-focused-viewer" || q.Op == "reveal"
	if b.worker != nil && !localViewerOp && localMute == nil && q.FileManager == nil && q.Op != "quit" && q.Op != "prepare-update" && q.Op != "apply-update" &&
		q.Op != "set-update-automation" && q.Op != "cancel-update" && q.Op != "cancel-pair" && q.Op != "reset-pair" && q.Op != "reset-local-identity" {
		workerCode = b.pollWorker(ctx, q.Op)
		if q.Op == "snapshot" && workerCode == "ok" && b.signal.pendingReload {
			if b.reloadSignal(ctx) == signalReloading {
				workerCode = "service-unavailable"
			}
		}
	}
	if q.Op != "quit" && q.Op != "stop-viewer" && localMute == nil {
		b.scheduleAudioOutputs(q.Op == "list-audio-outputs")
	}
	if !uiOp {
		uiOp, saveErr = b.handleUIPreference(q)
	}
	if q.viewportEdit != nil {
		uiOp = true
	}
	switch {
	case localMute != nil:
		wait, stop := context.WithTimeout(ctx, time.Second)
		applied := localMute.waitMute(wait, q.Mode == "muted")
		stop()
		if applied {
			reply = b.modelReply(false, nil, "ok", "")
		} else {
			reply = b.modelReply(false, nil, "setting-failed", "尚未确认播放设备已应用静音设置")
		}
	case q.Op == "quit":
		reply = idleDesktopReply("ok", "本机已退出远控")
	case q.FileManager != nil:
		// These operations address the current in-process controller viewer.
		reply = b.handleFileManager(ctx, q)
	case b.model != nil && localViewerOp:
		// Stopping our own viewer does not require an observation of the host.
		reply = b.handleModel(ctx, q)
	case q.Pair != nil && b.model != nil:
		reply = b.handlePair(q)
	case q.Group != nil:
		reply = b.handleGroup(ctx, q)
	case q.Op == "unpair-device" || q.Op == "host-block-controller" || q.Op == "host-unblock-controller" ||
		q.Op == "clear-all-peers" || q.Op == "reset-local-identity":
		reply = b.handlePeerManage(ctx, q)
	case workerCode != "ok":
		if workerCode == "refresh-failed" {
			reply = b.modelReply(false, nil, workerCode, "设备刷新失败")
		} else {
			reply = b.workerUnavailableReply(workerCode)
			reply.OK = uiOp
		}
	case b.model != nil && uiOp:
		reply = b.modelReply(q.Op == "set-host-clipboard-allowed", nil, "ok", "")
	case b.model != nil:
		if updateOp {
			q.Op = "snapshot"
		}
		reply = b.handleModel(ctx, q)
	default:
		msg := "此设备已有其他 LandRemote 实例在运行，当前窗口不会接管它的会话。"
		reply = idleDesktopReply("resident-in-use", msg)
		reply.OK = uiOp
	}
	switch {
	case b.worker != nil:
		reply.Mode = "service-controller"
		reply.ControllerAvailable = b.worker.latest != nil && q.Op != "quit"
		if q.Op == "quit" {
			reply.Message = "工作台已退出"
		}
	case b.model != nil:
		reply.Mode = "resident"
		reply.ControllerAvailable = q.Op != "quit"
	default:
		reply.Mode = "resident-in-use"
	}
	reply.HostObservable, reply.HostManageable = reply.ControllerAvailable, reply.ControllerAvailable
	if b.model != nil && b.model.o.disableInboundHost {
		reply.HostManageable = false
	}
	if b.worker != nil && b.worker.latest == nil && q.Op != "quit" &&
		workerCode != "identity-changed" && reply.Code != "identity-changed" {
		// Qt treats controllerAvailable=false as the end of its viewer.
		// Preserve only this local reservation. The missing snapshot supplies
		// no ready peers and no authority to operate the worker.
		m := b.model
		m.mu.Lock()
		if m.hasOutboundLocked() && m.id != nil {
			reply.ControllerAvailable = true
			reply.AudioMuted = m.audioMuted.Load()
			reply.ViewerSession, reply.ViewerSessions = m.viewerSessionsLocked(nil)
			if reply.Code == "service-unavailable" {
				reply.Code, reply.Message = "snapshot-unavailable", "暂时无法获取设备状态，正在重试…"
			}
		}
		m.mu.Unlock()
	}
	readErr := b.readUI(&reply)
	if saveErr != nil {
		reply.OK, reply.Code, reply.Message = false, "setting-failed", saveErr.Error()
	} else if readErr != nil && reply.OK && q.Group == nil && q.Op != "quit" && !(q.Op == "start" && reply.ViewerSession != nil) {
		reply.OK, reply.Code, reply.Message = false, "setting-failed", readErr.Error()
	}
	if q.Op == "snapshot" || q.Op == "refresh" {
		settings, _ := loadSignalSettings(b.dir)
		summary, _ := b.signalSummary(settings)
		reply.Signal = &summary
		reply.Firewall = localFirewall.cached()
	}
	reply.AppVersion, reply.AppCommit = currentAppVersion(), currentAppCommit()
	reply.ServiceInstalled, reply.ServiceRunning = b.installed, b.running
	projectUpdate(&reply)
	if reply.PairState == nil && b.model != nil {
		b.model.mu.Lock()
		reply.PairState = b.pairSnapshotLocked()
		b.model.mu.Unlock()
	}
	reply.FileManager = b.fileManagerSnapshot()
	if q.Op == "snapshot" {
		// An update operation can reuse snapshot construction, but the Qt
		// client only consumes asynchronous receipts on actual polls.
		if !updateOp {
			b.takeDiagResult(&reply)
		}
		b.takeFileManagerResult(&reply)
	}
	return reply
}
