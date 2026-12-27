package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"landremote/internal/diag"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

// Desktop JSONL runs only over the parent GUI's inherited stdio. Unlike the
// read-only status pipe, it is NOT a public control listener. No cache, lease or
// new signaling connection is created for each poll.
type updateAutomationChange struct {
	RequestID      string `json:"requestId"`
	ConfigRevision string `json:"configRevision"`
	AutoCheck      *bool  `json:"autoCheck"`
	AutoDownload   *bool  `json:"autoDownload"`
}

type updateReceipt struct {
	PreviousConfigRevision string `json:"previousConfigRevision,omitempty"`
	ConfigRevision         string `json:"configRevision,omitempty"`
	ReleaseID              string `json:"releaseId,omitempty"`
	PreflightID            string `json:"preflightId,omitempty"`
	DownloadID             string `json:"downloadId,omitempty"`
	RequestID              string `json:"requestId"`
	Operation              string `json:"operation"`
	Status                 string `json:"status"`
	Applied                bool   `json:"applied"`
	Persisted              bool   `json:"persisted"`
	Reason                 string `json:"reason"`
}

type desktopRequest struct {
	ServiceAction   string                 `json:"-"`
	PreflightID     string                 `json:"-"`
	UpdateRequestID string                 `json:"-"`
	ReleaseID       string                 `json:"-"`
	DownloadID      string                 `json:"-"`
	Manual          bool                   `json:"-"`
	UpdateSchema    int                    `json:"-"`
	UpdateResume    bool                   `json:"-"`
	Automation      updateAutomationChange `json:"-"`
	Pair            *desktopPairRequest    `json:"-"`
	Diag            *diagRequest           `json:"-"`
	FileManager     *fileManagerRequest    `json:"-"`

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
	Mode                string             `json:"mode,omitempty"`
	ReadOnly            bool               `json:"readOnly,omitempty"`
}
type desktopDevice struct {
	FirewallBlocked      bool            `json:"firewallBlocked,omitempty"`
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
func (d desktopDevice) MarshalJSON() ([]byte, error) {
	type device desktopDevice
	codec, chroma := d.MediaPrefs.VideoCodec, d.MediaPrefs.Chroma444
	d.MediaPrefs.VideoCodec, d.MediaPrefs.Chroma444 = "", false
	return json.Marshal(struct {
		device
		VideoCodec string `json:"videoCodec,omitempty"`
		Chroma444  bool   `json:"chroma444,omitempty"`
	}{device(d), codec, chroma})
}

// The shell passes through extra descriptor keys. Only sessions advertised
// through the bridge offer v2. Older viewers continue to send Hello v1.
type qtViewerSession struct {
	PipeVersions        []int  `json:"pipeVersions,omitempty"`
	AudioOutputControls bool   `json:"audioOutputControls,omitempty"`
	ClipboardControls   bool   `json:"clipboardControls,omitempty"`
	SessionID           string `json:"sessionId"`
	DeviceID            string `json:"deviceId"`
	DeviceName          string `json:"deviceName"`
	PipeName            string `json:"pipeName"`
	Token               string `json:"token"`
	ReadOnly            bool   `json:"readOnly"`
	State               string `json:"state"`
}

type desktopReply struct {
	CacheInfo         *cacheInfo                `json:"cacheInfo,omitempty"`
	Firewall          *firewallHealth           `json:"firewall,omitempty"`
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
	Transfer              *desktopTransferStatus  `json:"transfer,omitempty"`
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
	return desktopReply{AudioOutputs: []audioOutput{}, AudioOutputState: audioOutputState{Status: "unsupported"}, Mode: "resident-in-use", HostClipboardAllowed: true, ThemeMode: "light", AudioVolume: 100, HudVisible: true, Version: 1, OK: code == "ok", Code: code, Devices: []desktopDevice{}, Host: "离线", Message: msg, ControlPolicy: "unavailable", CloseMode: "exit"}
}

func validUpdateID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if c < '!' || c > '~' || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func parseDesktopRequest(line []byte) (desktopRequest, bool) {
	var q desktopRequest
	var header struct {
		Op string `json:"op"`
	}
	if json.Unmarshal(line, &header) != nil {
		return q, false
	}
	switch header.Op {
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
	case "start-pair", "cancel-pair", "reset-pair":
		return parseDesktopPair(line, header.Op)
	case "unpair-device", "clear-all-peers", "reset-local-identity":
		return parsePeerManageRequest(line, header.Op)
	case "get-diag-config", "set-diag-config", "export-diag", "upload-diag", "reveal-path":
		return parseDiagRequest(line)
	case "file-manager-list-local", "file-manager-list-remote", "file-manager-mkdir",
		"file-manager-rename", "file-manager-delete", "file-manager-upload", "file-manager-download",
		"file-manager-task-action", "file-manager-clear-tasks":
		return parseFileManagerRequest(line, header.Op)
	case "get-signal-config", "set-signal-config", "preview-signal-import", "export-signal-config", "probe-signal", "cancel-signal-probe", "signal-probe-status":
		return parseSignalRequest(line)
	case "snapshot":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			Schema  *int   `json:"updateSchema"`
			Resume  *bool  `json:"updateResume"`
		}
		if _, err := qtFields(line, "v", "op", "updateSchema", "updateResume"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || msg.Schema != nil && *msg.Schema != 4 || msg.Resume != nil && !*msg.Resume {
			return q, false
		}
		q.Version, q.Op, q.UpdateResume = 1, msg.Op, msg.Resume != nil
		if msg.Schema != nil {
			q.UpdateSchema = *msg.Schema
		}
		return q, true
	case "set-update-automation":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			updateAutomationChange
		}
		if _, err := qtFields(line, "v", "op", "requestId", "configRevision", "autoCheck", "autoDownload"); err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 || !validUpdateID(msg.RequestID) || !validUpdateID(msg.ConfigRevision) || msg.AutoCheck == nil && msg.AutoDownload == nil {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, Automation: msg.updateAutomationChange}, true
	case "set-update-config":
		fields, err := qtFieldsWithNullable(line, []string{"repo", "source", "mirrorUrl"},
			"v", "op", "requestId", "configRevision", "repo", "source", "mirrorUrl", "token", "clearToken")
		if err != nil {
			return q, false
		}
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
			updateConfigChange
		}
		if decodeQtJSON(line, &msg) != nil || msg.Version != 1 ||
			fields["requestId"] != nil && !validUpdateID(msg.RequestID) || fields["configRevision"] != nil && !validUpdateID(msg.ConfigRevision) ||
			(msg.Repo == nil && msg.Source == nil && msg.MirrorURL == nil && msg.Token == "" && !msg.ClearToken) {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateConfig: msg.updateConfigChange}, true
	case "prepare-update", "apply-update":
		var msg struct {
			Version         int    `json:"v"`
			Op              string `json:"op"`
			RequestID       string `json:"requestId"`
			ReleaseID       string `json:"releaseId"`
			PreflightID     string `json:"preflightId"`
			AllowDisconnect bool   `json:"allowDisconnect"`
			ClientPID       uint32 `json:"clientPid"`
		}
		keys := []string{"v", "op", "requestId", "releaseId"}
		if header.Op == "apply-update" {
			keys = append(keys, "preflightId", "allowDisconnect", "clientPid")
		}
		fields, err := qtFields(line, keys...)
		if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		if fields["requestId"] != nil || fields["releaseId"] != nil || fields["preflightId"] != nil {
			if len(fields) != len(keys) || !validUpdateID(msg.RequestID) || !cacheHex(msg.ReleaseID, 64) ||
				header.Op == "apply-update" && (!cacheHex(msg.PreflightID, 32) || msg.ClientPID == 0) {
				return q, false
			}
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateRequestID: msg.RequestID, ReleaseID: msg.ReleaseID,
			PreflightID: msg.PreflightID, AllowDisconnect: msg.AllowDisconnect, ClientPID: msg.ClientPID}, true
	case "probe-update-sources", "download-update", "cancel-update":
		var msg struct {
			Version    int    `json:"v"`
			Op         string `json:"op"`
			RequestID  string `json:"requestId"`
			Manual     *bool  `json:"manual"`
			ReleaseID  string `json:"releaseId"`
			DownloadID string `json:"downloadId"`
		}
		field := map[string]string{"probe-update-sources": "manual", "download-update": "releaseId", "cancel-update": "downloadId"}[header.Op]
		fields, err := qtFields(line, "v", "op", "requestId", field)
		if err != nil || decodeQtJSON(line, &msg) != nil || msg.Version != 1 ||
			fields["requestId"] != nil && !validUpdateID(msg.RequestID) ||
			fields["downloadId"] != nil && !validUpdateID(msg.DownloadID) ||
			fields["releaseId"] != nil && !cacheHex(msg.ReleaseID, 64) && (msg.ReleaseID != "" || msg.RequestID == "") ||
			msg.Op == "probe-update-sources" && (msg.Manual == nil || msg.RequestID == "") {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op, UpdateRequestID: msg.RequestID, ReleaseID: msg.ReleaseID, DownloadID: msg.DownloadID, Manual: msg.Manual != nil && *msg.Manual}, true
	case "check-update":
		var msg struct {
			Version int    `json:"v"`
			Op      string `json:"op"`
		}
		if decodeQtJSON(line, &msg) != nil || msg.Version != 1 {
			return q, false
		}
		return desktopRequest{Version: 1, Op: msg.Op}, true
	case "list-audio-outputs", "set-audio-output", "set-host-clipboard-allowed", "set-super-screen-on-connect", "set-media-prefs", "set-audio-volume", "set-hud-visible", "set-experimental-features", "set-theme-mode", "set-close-mode":
		return parseDesktopSettings(line, header.Op)
	}
	wire := struct {
		*desktopRequest
		ReadOnly json.RawMessage `json:"readOnly"`
	}{desktopRequest: &q}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if dec.Decode(&wire) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || q.Version != 1 {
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
		return q, q.Mode == "" && q.DeviceID == ""
	case "start", "reveal":
		return q, q.Mode == "" && validPeer()
	case "set-audio-mute":
		return q, q.DeviceID == "" && (q.Mode == "muted" || q.Mode == "unmuted")
	case "set-close":
		return q, q.DeviceID == "" && (q.Mode == "hide" || q.Mode == "exit")
	case "set-control":
		return q, q.DeviceID == "" && (q.Mode == "allowed" || q.Mode == "read-only")
	case "refresh", "disconnect", "stop-viewer", "quit":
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
	case "list-audio-outputs":
		var msg envelope
		return q, decodeQtJSON(line, &msg) == nil && msg.Version == 1
	case "set-audio-output":
		var msg struct {
			envelope
			ID string `json:"audioOutputDeviceId"`
		}
		if decodeSettings(line, &msg, "audioOutputDeviceId") != nil || msg.Version != 1 || !validOutputID(msg.ID) {
			return q, false
		}
		q.AudioOutputDeviceID = msg.ID
	case "set-host-clipboard-allowed", "set-experimental-features":
		var msg struct {
			envelope
			Enabled *bool `json:"enabled"`
		}
		if decodeSettings(line, &msg, "enabled") != nil || msg.Version != 1 || msg.Enabled == nil {
			return q, false
		}
		q.Enabled = *msg.Enabled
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
	case "set-media-prefs":
		var msg struct {
			envelope
			peerMediaConfig
			DeviceID string `json:"deviceId"`
			ID       string `json:"id"`
		}
		if err := decodeSettings(line, &msg, mediaFields...); err != nil || msg.Version != 1 || validatePeerMediaConfig(msg.peerMediaConfig) != nil {
			return q, false
		}
		id := msg.DeviceID
		if msg.ID != "" {
			if id != "" {
				return q, false
			}
			id = msg.ID
		}
		_, err := hex.DecodeString(id)
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) != nil {
			return q, false
		}
		_, q.OutputPresent = fields["audioOutputDeviceId"]
		if raw, present := fields["videoCodec"]; present {
			if string(raw) == "null" {
				return q, false
			}
			if msg.VideoCodec == "" {
				msg.VideoCodec = rendezvous.VideoCodecAuto
			}
		}
		if raw, present := fields["chroma444"]; present {
			if string(raw) == "null" {
				return q, false
			}
			msg.chroma444Present = true
		}
		q.MediaPrefs, q.DeviceID = msg.peerMediaConfig, id
		return q, err == nil && len(id) == 64 && strings.ToLower(id) == id
	case "set-audio-volume":
		var msg struct {
			envelope
			Volume int `json:"volume"`
		}
		if decodeSettings(line, &msg, "volume") != nil || msg.Version != 1 || msg.Volume < 0 || msg.Volume > 100 {
			return q, false
		}
		q.Volume = msg.Volume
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
	// EOF is the GUI lifetime lease, including a crashed GUI. Cancellation also
	// wakes a bridge blocked waiting for the next line on its owned input pipe.
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	defer stop()
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 4096), 65536)
	enc := json.NewEncoder(out)
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		q, valid := parseDesktopRequest(lines.Bytes())
		clear(lines.Bytes())
		reply := idleDesktopReply("bad-request", "请求格式或协议版本不受支持")
		if valid {
			reply = handle(q)
		}
		if err := enc.Encode(reply); err != nil {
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

var desktopWorker = func(string) workbenchDialer { return nil }

func newServiceBridge(ctx context.Context, o residentOptions, dial workbenchDialer) *desktopBridge {
	o.redact = true
	w := &workbenchBackend{dial: dial, store: openPeerStore(o.dir)}
	m := initTrayModel(ctx, o, nil, w)
	m.qtViewers = true
	w.ctx = m.ctx
	w.changes = ipNotifications(m.ctx)
	return &desktopBridge{dir: o.dir, worker: w, model: m, updater: newAppUpdater(ctx, o.dir), residentActive: func() sessionActivity { return workerActivity(ctx, dial) }}
}

// A restarting worker may not have provisioned its identity yet. Retry on
// each poll. Never create a key, acquire the resident mutex or start WSS.
func (b *desktopBridge) pollWorker(ctx context.Context, op string) string {
	if op != "refresh" {
		op = "snapshot"
	}
	return b.checkWorkerSnapshot(b.worker.command(ctx, workbenchRequest{Op: op}))
}

// Every worker command returns a new observation. A missing observation
// invalidates readiness, but only the viewer pipe can report its own EOF.
func (b *desktopBridge) checkWorkerSnapshot(code string) string {
	m := b.model
	m.mu.Lock()
	defer m.mu.Unlock()
	s := b.worker.latest
	if s == nil {
		if m.viewer == nil {
			m.id = nil
		}
		return "service-unavailable"
	}
	if m.id == nil {
		m.id, _ = rendezvous.LoadExistingIdentity(b.dir)
	}
	if m.id == nil || s.DeviceID != m.id.DeviceID {
		b.worker.latest = nil
		if m.viewer != nil {
			m.viewer.cancel()
			return "identity-changed"
		} else {
			m.id = nil
		}
		return "service-unavailable"
	}
	clearWorkerStartupError(b.dir)
	return code
}

type desktopBridge struct {
	install          installControl
	updateNegotiated bool
	diagJob          *diagJob
	lastDiag         diagExport
	fileManagerJobs  []*fileManagerJob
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
		busy := m.viewer != nil || m.pairing || m.maintenance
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
	if b.worker != nil {
		b.model.close()
	}
	if b.releaseUpdate != nil {
		b.releaseUpdate()
		b.releaseUpdate = nil
	}
}

func (b *desktopBridge) updateGuard() (func(), sessionActivity) {
	guard := b.guard
	if guard == nil {
		guard = guardUpdate
	}
	release, activity := guard(b.dir)
	if activity == sessionIdle && release == nil {
		activity = sessionUnknown
	}
	return release, activity
}

// Bare development builds have no detached helper. Hold byte 0 from
// the inactivity check through ShellExecute and until the bridge exits.
func (b *desktopBridge) applyUpdate() error {
	return b.applyDevelopmentUpdate(nil)
}

func (b *desktopBridge) applyDevelopmentUpdate(permit *installPermit) error {
	release, activity := b.updateGuard()
	if activity == sessionIdle {
		if isMaintenanceAdmissionActive(b.dir) {
			release()
			return b.updater.rejectApply(updateMaintenanceBusy)
		}
		if b.model != nil {
			ms, a, err := b.model.maintenanceSnapshotV2(b.updater.ctx)
			in, out := activeDirections(a)
			if err != nil || ms.Active || !displayJournalsClear(b.dir) {
				activity = sessionUnknown
			} else if in || out || a.ActiveSessions != 0 || a.SuperScreenActive {
				activity = sessionActive
			}
		}
		if (b.model == nil || b.worker != nil) && b.residentActive == nil {
			activity = sessionUnknown
		}
		if activity == sessionIdle && b.residentActive != nil {
			activity = b.residentActive()
			if activity == sessionPipeDenied && b.model == nil && b.worker == nil {
				// Only the already acquired kernel lease can substitute for this RPC.
				activity = sessionIdle
			}
		}
	}
	if activity == sessionIdle {
		if err := b.updater.applyInstaller(permit); err != nil {
			release()
			return err
		}
		// ShellExecute returns before Setup stops the worker.
		b.releaseUpdate = release
		return nil
	}
	if release != nil {
		release()
	}
	if activity == sessionActive {
		return errUpdateSessionActive
	}
	return b.updater.rejectApply("无法确认远程会话状态，请稍后重试")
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
	case "set-theme-mode":
		return true, b.updateUI(func(c *controllerUIConfig) { c.ThemeMode = q.Mode })
	case "set-close-mode":
		return true, b.setCloseMode(q.Mode)
	case "list-audio-outputs":
		return true, nil
	case "set-audio-output":
		if b.model != nil {
			return true, b.model.setGlobalOutput(q.AudioOutputDeviceID)
		}
		return true, b.updateUI(func(c *controllerUIConfig) { c.AudioOutputDeviceID = q.AudioOutputDeviceID })
	case "set-audio-volume":
		if b.model != nil {
			return true, b.model.setAudioVolume(q.Volume)
		}
		return true, b.updateUI(func(c *controllerUIConfig) { c.AudioVolume = q.Volume })
	case "set-experimental-features":
		return true, b.updateUI(func(c *controllerUIConfig) { c.ExperimentalFeatures = q.Enabled })
	case "set-hud-visible":
		return true, b.updateUI(func(c *controllerUIConfig) { c.HudVisible = q.Visible })
	default:
		return false, nil
	}
}

// Another desktop window can change either preference file between polls.
func (b *desktopBridge) readUI(reply *desktopReply) error {
	ui, uiErr := loadControllerUIConfig(b.dir)
	reply.ThemeMode, reply.CloseModeConfigured = ui.ThemeMode, ui.CloseModeConfigured
	reply.ExperimentalFeatures = ui.ExperimentalFeatures
	reply.AudioVolume, reply.HudVisible = ui.AudioVolume, ui.HudVisible
	reply.AudioOutputDeviceID = ui.AudioOutputDeviceID
	s := audioOutputState{RequestedID: ui.AudioOutputDeviceID}
	list := b.outputs.snapshot()
	if m := b.model; m != nil {
		m.mu.Lock()
		if m.viewer != nil {
			s = m.viewer.output
		}
		list = m.outputs.snapshot()
		m.mu.Unlock()
	}
	reply.AudioOutputsSupported, reply.AudioOutputs, reply.AudioOutputError = list.Supported, list.Devices, list.Error
	reply.AudioOutputState = list.describe(s)
	closeMode, closeErr := managerCloseSetting(b.dir)
	reply.CloseMode = "hide"
	if closeMode == quitManager {
		reply.CloseMode = "exit"
	}
	// Policy read failures veto sharing. Keep the workbench available for repair.
	reply.HostClipboardAllowed = false
	if b.dir != "" {
		reply.HostClipboardAllowed, _ = readHostClipboardAllowed(b.dir)
	}
	return errors.Join(uiErr, closeErr)
}

func (b *desktopBridge) workerUnavailableReply(code string) desktopReply {
	reply := idleDesktopReply(code, "正在连接后台系统服务…")
	if b.worker == nil {
		return reply
	}
	if message, ok := readWorkerStartupError(b.dir); ok {
		reply.Message, reply.ServiceStartFailed = message, true
		return reply
	}
	// Only check URL sources. Polling the UI must not read the enrollment token.
	if (b.model == nil || b.model.o.direct.listen == "" && strings.TrimSpace(b.model.o.signal) == "") && strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL")) == "" {
		cfg, err := loadSignalSettings(b.dir)
		if err == nil && cfg.source == "none" {
			reply.Message, reply.ServiceStartFailed = missingSignalMessage, true
		}
	}
	return reply
}

func (b *desktopBridge) handle(ctx context.Context, q desktopRequest) desktopReply {
	if b.dir == "" && b.model != nil {
		b.dir = b.model.o.dir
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
		b.model.mu.Unlock()
	}
	var uiOp bool
	var saveErr error
	if q.Op == "set-audio-volume" || q.Op == "set-audio-output" {
		uiOp, saveErr = b.handleUIPreference(q)
	}
	if b.updater == nil {
		b.updater = newAppUpdater(ctx, b.dir)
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
	b.reconcileInstall(ctx, q.Op == "check-update" || q.Op == "prepare-update")
	if time.Since(b.serviceChecked) >= 2*time.Second {
		b.refreshServiceStatus()
	}
	var reply desktopReply
	var initial desktopUpdateStatus
	var preflight *desktopUpdatePreflight
	var err error
	updateOp := true
	operation := q.Op
	var requestID string
	var result automationResult
	negotiationErr := errors.New("请先协商更新设置版本")
	switch q.Op {
	case "snapshot":
		updateOp = false
		b.reconcileAbortedMaintenance(ctx)
		if q.UpdateResume && !b.updateNegotiated {
			err = negotiationErr
		} else {
			if q.UpdateSchema == 4 {
				b.updateNegotiated = true
			}
			if b.updateNegotiated {
				if !b.updater.installInProgress() {
					b.updater.refreshConfig(ctx)
				}
				b.startUpdateScheduler()
				if q.UpdateResume {
					b.updater.invalidateProbes()
					b.updater.resumeUpdates()
				}
			}
		}
	case "set-update-automation":
		a := q.Automation
		requestID = a.RequestID
		if !b.updateNegotiated {
			err = negotiationErr
		} else if b.updater.installInProgress() {
			err = errors.New("更新操作进行中")
		} else {
			result, err = b.updater.setAutomation(ctx, a.ConfigRevision, a.AutoCheck, a.AutoDownload)
			b.updater.wakeUpdates()
		}
	case "set-update-config":
		c := q.UpdateConfig
		requestID = c.RequestID
		if !b.updateNegotiated && (c.RequestID != "" || c.ConfigRevision != "" || c.Source != nil && *c.Source == "auto") {
			err = negotiationErr
		} else if b.updateNegotiated && c.ConfigRevision == "" {
			err = errStaleRevision
		} else {
			err = b.updater.setConfig(c)
			b.updater.wakeUpdates()
			result.Applied, result.Persisted = err == nil, err == nil
		}
	case "check-update":
		initial, err = b.updater.startCheck()
	case "probe-update-sources", "download-update", "cancel-update":
		requestID = q.UpdateRequestID
		if !b.updateNegotiated && (q.Op == "probe-update-sources" || requestID != "" || q.ReleaseID != "" || q.DownloadID != "") {
			err = negotiationErr
			break
		}
		switch q.Op {
		case "probe-update-sources":
			initial, err = b.updater.startProbe(q.Manual)
		case "download-update":
			initial, err = b.updater.startDownload(q.ReleaseID, b.updateNegotiated)
		case "cancel-update":
			initial, err = b.updater.cancelDownload(q.DownloadID)
			result.Applied = err == nil
		}
	case "prepare-update", "apply-update":
		requestID = q.UpdateRequestID
		if !b.updateNegotiated && (requestID != "" || q.ReleaseID != "" || q.PreflightID != "") {
			err = negotiationErr
		} else if q.Op == "prepare-update" {
			preflight, err = b.prepareUpdate(ctx, q)
			result.Applied = err == nil && !preflight.Blocked
		} else {
			initial, err = b.startUpdate(q)
		}
	default:
		updateOp = false
	}
	workerCode := "ok"
	// Preflight and apply already queried maintenance. A presentation-only
	// poll here can also starve pending automation controls during shutdown.
	if b.worker != nil && localMute == nil && q.FileManager == nil && q.Op != "quit" && q.Op != "prepare-update" && q.Op != "apply-update" &&
		q.Op != "set-update-automation" && q.Op != "cancel-update" && q.Op != "cancel-pair" && q.Op != "reset-pair" && q.Op != "reset-local-identity" {
		workerCode = b.pollWorker(ctx, q.Op)
		if q.Op == "snapshot" && workerCode == "ok" && b.signal.pendingReload {
			if b.reloadSignal(ctx) == signalReloading {
				workerCode = "service-unavailable"
			}
		}
	}
	refresh := q.Op == "list-audio-outputs"
	if b.model != nil {
		if q.Op == "start" || q.Op == "stop-viewer" || q.Op == "quit" || b.model.outputRefresh.Load() {
			b.model.scheduleOutputRefresh(refresh)
		} else if localMute == nil && !uiOp {
			b.model.refreshOutputs(refresh)
		}
	} else {
		b.outputs.refresh(refresh)
	}
	if !uiOp {
		uiOp, saveErr = b.handleUIPreference(q)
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
	case b.model != nil && q.Op == "stop-viewer":
		// Stopping our own viewer does not require an observation of the host.
		reply = b.handleModel(ctx, q)
	case q.Pair != nil && b.model != nil:
		reply = b.handlePair(q)
	case q.Op == "unpair-device" || q.Op == "clear-all-peers" || q.Op == "reset-local-identity":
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
		if v := m.viewer; v != nil && m.id != nil {
			reply.ControllerAvailable = true
			reply.AudioMuted = m.audioMuted.Load()
			if v.qt != nil {
				session := v.qt.snapshot()
				reply.ViewerSession = &session
			}
			if reply.Code == "service-unavailable" {
				reply.Code, reply.Message = "snapshot-unavailable", "暂时无法获取设备状态，正在重试…"
			}
		}
		m.mu.Unlock()
	}
	readErr := b.readUI(&reply)
	if saveErr != nil {
		reply.OK, reply.Code, reply.Message = false, "setting-failed", saveErr.Error()
	} else if readErr != nil && reply.OK && q.Op != "quit" && !(q.Op == "start" && reply.ViewerSession != nil) {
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
	reply.Update = b.updater.Snapshot()
	reply.UpdatePreflight = preflight
	if initial.State != "" {
		reply.Update = initial
	}
	reply.Update.UpdateNegotiated = b.updateNegotiated
	if b.updateNegotiated {
		b.updater.mu.Lock()
		cfg := b.updater.config
		if cfg.Source != "" {
			reply.Update.Source = cfg.Source
		}
		if cfg.Source == "auto" && cfg.MirrorURL != "" {
			reply.Update.MirrorURL = cfg.MirrorURL
		}
		b.updater.mu.Unlock()
	}
	if requestID != "" || b.updateNegotiated && (operation == "download-update" || operation == "cancel-update" || operation == "prepare-update" || operation == "apply-update") {
		receipt := &updateReceipt{RequestID: requestID, Operation: operation, Status: "applied", Applied: result.Applied, Persisted: result.Persisted}
		receipt.PreviousConfigRevision, receipt.ConfigRevision = result.PreviousConfigRevision, result.ConfigRevision
		if operation == "download-update" || operation == "prepare-update" || operation == "apply-update" {
			receipt.ReleaseID, receipt.PreflightID = q.ReleaseID, q.PreflightID
			if receipt.ReleaseID == "" {
				receipt.ReleaseID = reply.Update.ReleaseID
			}
			if preflight != nil {
				receipt.PreflightID = preflight.PreflightID
			}
		}
		if err != nil {
			receipt.Status, receipt.Reason = "rejected", err.Error()
		} else if preflight != nil && preflight.Blocked {
			receipt.Status, receipt.Reason = "rejected", preflight.BlockReason
		} else if operation == "download-update" || operation == "probe-update-sources" || operation == "apply-update" {
			receipt.Status = "accepted"
			if operation == "download-update" {
				receipt.DownloadID = initial.DownloadID
			}
		} else if operation == "cancel-update" {
			receipt.DownloadID = q.DownloadID
		} else if result.Pending {
			receipt.Status, receipt.Reason = "pending", "正在等待后台操作停止"
		}
		reply.UpdateReceipt = receipt
	}
	if !updateOp && err == negotiationErr {
		reply.OK, reply.Code, reply.Message = false, "update_failed", err.Error()
	}
	if updateOp {
		reply.OK, reply.Code, reply.Message = true, "ok", reply.Update.Message
		if err != nil {
			reply.OK, reply.Code, reply.Message = false, "update_failed", err.Error()
			if reply.Update.State != "error" && reply.Update.State != "ready" {
				reply.Update.Message = err.Error()
			}
		} else if reply.Update.State == "applying" {
			reply.Code = "update_launching"
		}
	}
	if reply.PairState == nil && b.model != nil {
		b.model.mu.Lock()
		reply.PairState = b.pairSnapshotLocked()
		b.model.mu.Unlock()
	}
	reply.FileManager = b.fileManagerSnapshot()
	for i := range reply.Devices {
		d := &reply.Devices[i]
		d.CanFileManager = reply.FileManager.Available && d.DeviceID == reply.FileManager.DeviceID && d.Phase == "connected"
	}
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

func (b *desktopBridge) handleModel(ctx context.Context, q desktopRequest) desktopReply {
	m := b.model
	code, msg := "ok", ""
	var started *qtViewerSession
	switch q.Op {
	case "set-super-screen-on-connect", "set-media-prefs", "set-clipboard-sync", "set-file-transfer":
		paired := false
		for _, p := range m.snapshot().peers {
			if p.ID == q.DeviceID {
				paired = true
				break
			}
		}
		if !paired {
			code, msg = "unknown-peer", "未找到已配对设备"
		} else if q.Op == "set-super-screen-on-connect" {
			_, err := updateDisplayPrefs(m.o.dir, q.DeviceID, func(c peerDisplayConfig) (peerDisplayConfig, error) {
				c.SuperScreenOnConnect = q.Enabled
				return c, nil
			})
			if err != nil {
				code, msg = "setting-failed", err.Error()
			}
		} else if q.Op == "set-media-prefs" {
			if err := m.setMediaPrefs(q.DeviceID, q.MediaPrefs, q.OutputPresent); err != nil {
				code, msg = "setting-failed", err.Error()
			}
		} else if err := preferencesFor(m.o.dir, q.DeviceID).set(q.Op == "set-file-transfer", q.Mode == "on"); err != nil {
			code, msg = "setting-failed", "无法保存设备设置"
		}
	case "send-files", "cancel-transfer":
		m.mu.Lock()
		var session *sharingEpoch
		if v := m.viewer; v != nil && v.verified && (q.Op == "cancel-transfer" || v.peer == q.DeviceID) {
			session = v.sharing
		}
		m.mu.Unlock()
		if q.Op == "cancel-transfer" {
			if session != nil {
				session.CancelTransfer()
			}
		} else {
			kind := transfer.Downloads
			if q.DestDir != "" {
				kind = transfer.Explicit
			}
			if session == nil || session.SendFiles(q.Paths, kind, q.DestDir, false, 0, 0) != nil {
				code, msg = "transfer-unavailable", "当前会话无法发送文件"
			}
		}
	case "snapshot": // read only; a timer must not reconnect or take over a peer
	case "refresh":
		if b.worker == nil {
			m.refresh()
		}
	case "start":
		code, started = m.viewSession(q.DeviceID, "auto", q.ReadOnly, m.qtViewers)
	case "stop-viewer":
		m.mu.Lock()
		v := m.viewer
		m.mu.Unlock()
		if v != nil && v.cancel != nil {
			v.cancel()
			wait, stop := context.WithTimeout(ctx, 2*time.Second)
			select {
			case <-v.done:
			case <-wait.Done():
				code, msg = "stop-failed", "未能确认查看器已关闭"
			}
			stop()
		}
	case "reveal":
		m.mu.Lock()
		v := m.viewer
		if v == nil || v.peer != q.DeviceID || (!v.verified && v.qt == nil) || v.reveal == nil {
			m.mu.Unlock()
			code, msg = "no-viewer", "该设备没有可唤回的本机查看器"
		} else {
			show := v.reveal
			m.mu.Unlock()
			wait, stop := context.WithTimeout(ctx, time.Second)
			foreground := show(wait)
			stop()
			if !foreground {
				code, msg = "not-foreground", "查看器已关闭或 Windows 未允许前置；请查看任务栏"
			}
		}
	case "disconnect", "set-control":
		m.mu.Lock()
		backend := m.backendLocked()
		m.mu.Unlock()
		if backend == nil {
			code = "host-unavailable"
			if q.Op == "disconnect" {
				code = "not-controlled"
			}
		} else {
			wait, stop := context.WithTimeout(ctx, 2*time.Second)
			cmd := workbenchRequest{Op: q.Op}
			if q.Op == "set-control" {
				allow := q.Mode == "allowed"
				cmd.Allowed = &allow
			}
			code = backend.command(wait, cmd)
			stop()
			if b.worker != nil {
				code = b.checkWorkerSnapshot(code)
			}
		}
		switch code {
		case "service-unavailable", "identity-changed":
			return b.workerUnavailableReply(code)
		case "not-controlled":
			msg = "本机当前未被控制"
		case "host-unavailable":
			msg = "本机服务未就绪"
		case "policy-failed":
			msg = "未能确认本机键鼠权限已保存"
		case "disconnect-failed":
			msg = "无法确认入站远控已断开"
		}
	case "set-close": // Legacy command remains restricted to the owner.
		if err := b.setCloseMode(q.Mode); err != nil {
			code, msg = "setting-failed", "无法保存关闭设置"
		}
	default:
		return idleDesktopReply("bad-request", "未知操作")
	}
	return b.modelReply(q.Op == "snapshot", started, code, msg)
}

func (b *desktopBridge) modelReply(snapshot bool, started *qtViewerSession, code, msg string) desktopReply {
	m := b.model
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.snapshotLocked()
	// A serverless installation may not have a status tracker yet.
	if m.r == nil && m.external == nil && m.id != nil && m.o.dir != "" {
		records, _ := openPeerStore(m.o.dir).List()
		for _, rec := range records {
			if rec.Role == rendezvous.RoleHost && !rec.IsRevoked() {
				s.peers = append(s.peers, PeerStatus{ID: rec.DeviceID, Label: rec.Label})
			}
		}
	}
	residents := makeStatusSnapshot(s.peers, false)
	var viewerSession *qtViewerSession
	if m.viewer != nil {
		connected := m.viewer.verified && m.viewer.reveal != nil
		if m.viewer.qt != nil {
			current := m.viewer.qt.snapshot()
			connected = current.State == "connected"
			if snapshot || (started != nil && started.SessionID == current.SessionID) {
				viewerSession = &current
			}
		}
		for i := range residents.Devices {
			p := &residents.Devices[i]
			switch {
			case p.DeviceID == m.viewer.peer && connected:
				p.Phase = "connected" // our own viewer, never another controller's Busy bit
			case p.Phase == "ready":
				p.Phase = "waiting" // one viewer per runtime
			}
		}
	}
	if viewerSession == nil {
		viewerSession = started
	}
	if msg == "" {
		msg = s.msg
	}
	policy := "unavailable"
	if !m.o.disableInboundHost && (m.external != nil || (m.r != nil && !m.r.stopped())) {
		policy = "read-only"
		if s.allow {
			policy = "allowed"
		}
	}
	devices := make([]desktopDevice, 0, len(residents.Devices))
	var progress *desktopTransferStatus
	if v := m.viewer; v != nil && v.sharing != nil && v.verified {
		progress = v.sharing.status()
	}
	for i, row := range residents.Devices {
		p := s.peers[i]
		prefs, _, _ := preferencesFor(m.o.dir, row.DeviceID).snapshot()
		canSend := false
		if v := m.viewer; v != nil && v.peer == row.DeviceID && v.sharing != nil && v.verified {
			canSend = v.sharing.fileReady()
		}
		media, err := loadPeerMediaConfig(m.o.dir, row.DeviceID)
		// viewSession already validated the selected peer before reserving its pipe.
		if err != nil && code == "ok" && started == nil {
			code, msg = "setting-failed", err.Error()
		}
		display, displayErr := loadPeerDisplayConfig(m.o.dir, row.DeviceID)
		devices = append(devices, desktopDevice{
			statusDevice:         row,
			FirewallBlocked:      p.Online && p.UpdatedAt != 0 && p.InboundFirewallOK != nil && !*p.InboundFirewallOK,
			SuperScreenOnConnect: displayErr == nil && display.SuperScreenOnConnect,
			MediaPrefs:           media, ClipboardSync: prefs.Clipboard, FileTransfer: prefs.Files, CanSendFiles: canSend,
		})
	}
	return desktopReply{PairState: b.pairSnapshotLocked(), ViewerSession: viewerSession, Transfer: progress, Version: 1, OK: code == "ok", Code: code, AudioMuted: m.audioMuted.Load(), Devices: devices, Host: s.host, Message: msg, CanDisconnect: s.busy, ControlPolicy: policy}
}
