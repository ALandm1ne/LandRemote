//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
)

type fileManagerTestPair struct {
	host, controller    *sharingEpoch
	hostRoot, localRoot string
	grant               atomic.Uint64
	entered, release    chan struct{}
	stall               atomic.Bool
}

func newLoopbackTestPeerConnection() (*webrtc.PeerConnection, error) {
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
}

func newFileManagerTestPair(t *testing.T) *fileManagerTestPair {
	t.Helper()
	return newFileManagerPairAt(t, t.TempDir())
}

func newFileManagerPairAt(t *testing.T, home string) *fileManagerTestPair {
	t.Helper()
	p := &fileManagerTestPair{hostRoot: home, localRoot: t.TempDir(),
		entered: make(chan struct{}, 1), release: make(chan struct{}, 1)}
	p.grant.Store(1)
	backend := func(root string) *sharingBackend {
		b, _, store := loopSharing(t)
		b.legacy = false
		b.fileProfile = func() (string, error) { return root, nil }
		b.storage = func() (transfer.FileStore, func(func() error) error, func() error, error) {
			calls := 0
			return store, func(op func() error) error {
				calls++
				if calls == 16 && p.stall.CompareAndSwap(true, false) {
					p.entered <- struct{}{}
					select {
					case <-p.release:
					case <-t.Context().Done():
					}
				}
				return op()
			}, func() error { return nil }, nil
		}
		return b
	}
	p.host = newSharingEpoch(t.Context(), backend(p.hostRoot), preferencesFor(t.TempDir(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), p.grant.Load, true, true, false)
	p.controller = newSharingEpoch(t.Context(), backend(p.localRoot), preferencesFor(t.TempDir(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), func() uint64 { return 1 }, true, true, true)
	pc, err := newLoopbackTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	ph, err := newLoopbackTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case p.release <- struct{}{}:
		default:
		}
		p.controller.close()
		p.host.close()
		pc.Close()
		ph.Close()
	})
	p.host.filesV2, p.controller.filesV2 = true, true
	p.host.activate()
	p.controller.activate()
	ph.OnDataChannel(func(d *webrtc.DataChannel) {
		if !p.host.bind(d) {
			_ = d.Close()
		}
	})
	for _, label := range []string{clipboardwire.ChannelLabel, transfer.ChannelLabel, transfer.ChannelLabelV2} {
		d, err := pc.CreateDataChannel(label, nil)
		if err != nil || !p.controller.bind(d) {
			t.Fatalf("bind %s: %v", label, err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	if err := ph.SetRemoteDescription(*pc.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := ph.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered = webrtc.GatheringCompletePromise(ph)
	if err := ph.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	if err := pc.SetRemoteDescription(*ph.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "file-manager DataChannel", p.controller.fileManagerReady)
	return p
}

func waitFileManagerTask(t *testing.T, s *sharingEpoch, index int, state string) fileManagerTask {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	var task fileManagerTask
	for time.Now().Before(deadline) {
		tasks := s.fileManagerTasks()
		if len(tasks) > index {
			task = tasks[index]
			if task.State == state {
				return task
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %d = %+v, want %s", index, task, state)
	return task
}

func TestPairedTransferV2Negotiation(t *testing.T) {
	hello := rendezvous.VideoHelloPayload{FileTransfer: true, FileTransferVersion: 2, Clipboard: true, ClipboardVersion: 2}
	for _, tt := range []struct {
		ready   rendezvous.VideoReadyPayload
		files   bool
		version int
	}{
		{rendezvous.VideoReadyPayload{ControlMode: "desktop", FileTransfer: true}, true, 0},
		{rendezvous.VideoReadyPayload{ControlMode: "desktop", FileTransfer: true, FileTransferVersion: 2}, true, 2},
		{rendezvous.VideoReadyPayload{ControlMode: "desktop", FileTransfer: true, FileTransferVersion: 3}, true, 0},
		{rendezvous.VideoReadyPayload{FileTransfer: true, FileTransferVersion: 2}, false, 0},
	} {
		got := agreedVideoHello(hello, tt.ready)
		if got.FileTransfer != tt.files || got.FileTransferVersion != tt.version {
			t.Fatalf("agreed HELLO = %+v for %+v", got, tt.ready)
		}
	}
}

func TestPairedTransferV2Loopback(t *testing.T) {
	p := newFileManagerTestPair(t)
	s := p.controller
	if s.remoteFileRoots() != nil {
		t.Fatal("single-root host advertised drives")
	}
	d, err := listRemoteFileManagerDir(t.Context(), "peer", "", s.remoteFileRoots(), s.fileManagerDir)
	if err != nil || d.Path != "" || d.Parent != "" || d.QuickRoots != nil {
		t.Fatalf("legacy listing %+v, %v", d, err)
	}
	if err := s.enqueueFileManager("download", []string{"C:/outside"}, p.localRoot, transfer.ConflictRename); !errors.Is(err, transfer.ErrPathOutsideRoot) {
		t.Fatalf("drive sent to legacy host: %v", err)
	}
	call := func(q transfer.DirRequest) (transfer.DirResponse, error) { return s.fileManagerDir(t.Context(), q) }
	if _, err := call(transfer.DirRequest{Op: transfer.DirMkdir, Path: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(transfer.DirRequest{Op: transfer.DirMkdir, Path: "../escape"}); !errors.Is(err, transfer.ErrPathOutsideRoot) {
		t.Fatalf("outside jail: %v", err)
	}
	src := filepath.Join(p.localRoot, "sample.bin")
	data := bytes.Repeat([]byte("LandRemote transfer test\n"), 1<<18)
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	p.stall.Store(true)
	if err := s.enqueueFileManager("upload", []string{src}, "work", transfer.ConflictRename); err != nil {
		t.Fatal(err)
	}
	active := waitFileManagerTask(t, s, 0, "running")
	id, err := strconv.ParseUint(active.ID, 10, 64)
	if err != nil || id&1 == 0 {
		t.Fatalf("upload ID %s", active.ID)
	}
	select {
	case <-p.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("receiver did not reach the disk fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := s.fileManagerDir(ctx, transfer.DirRequest{Op: transfer.DirList}); err != nil {
		t.Fatalf("directory RPC stalled behind receiver disk: %v", err)
	}
	if err := s.fileManagerTaskAction(id, "pause"); err != nil {
		t.Fatal(err)
	}
	p.release <- struct{}{}
	waitFileManagerTask(t, s, 0, "paused")
	sharingWait(t, "checkpoint saved", func() bool {
		entries, _ := filepath.Glob(filepath.Join(p.hostRoot, "work", ".landremote-*.lrpart.json"))
		if len(entries) != 1 {
			return false
		}
		b, _ := os.ReadFile(entries[0])
		var rec transfer.CheckpointRecord
		return json.Unmarshal(b, &rec) == nil && rec.ReceivedBytes > 0
	})
	if err := s.fileManagerTaskAction(id, "resume"); err != nil {
		t.Fatal(err)
	}
	result := waitFileManagerTask(t, s, 0, "complete")
	if result.ID != active.ID || result.ResolvedPath != "work/sample.bin" || result.BytesTransferred != int64(len(data)) {
		t.Fatalf("resumed task: %+v", result)
	}
	if b, err := os.ReadFile(filepath.Join(p.hostRoot, "work", "sample.bin")); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("uploaded file: %d bytes, %v", len(b), err)
	}
	if err := s.enqueueFileManager("download", []string{"work/sample.bin"}, p.localRoot, transfer.ConflictRename); err != nil {
		t.Fatal(err)
	}
	download := waitFileManagerTask(t, s, 1, "complete")
	did, err := strconv.ParseUint(download.ID, 10, 64)
	if err != nil || did&1 != 0 || download.ResolvedPath == "sample.bin" || download.ResolvedPath == "" {
		t.Fatalf("download conflict result: %+v", download)
	}
	if b, err := os.ReadFile(filepath.Join(p.localRoot, download.ResolvedPath)); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("downloaded file: %d bytes, %v", len(b), err)
	}
	if err := s.enqueueFileManager("download", []string{"work"}, p.localRoot, transfer.ConflictSkip); err != nil {
		t.Fatal(err)
	}
	waitFileManagerTask(t, s, 2, "failed")
	s.clearFileManagerTasks()
	if tasks := s.fileManagerTasks(); len(tasks) != 0 {
		t.Fatalf("terminal queue: %+v", tasks)
	}

	if _, err := call(transfer.DirRequest{Op: transfer.DirMkdir, Path: "aborted"}); err != nil {
		t.Fatal(err)
	}
	p.stall.Store(true)
	if err := s.enqueueFileManager("upload", []string{src}, "aborted", transfer.ConflictRename); err != nil {
		t.Fatal(err)
	}
	abort := waitFileManagerTask(t, s, 0, "running")
	abortID, err := strconv.ParseUint(abort.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("receiver did not reach the cancel fixture")
	}
	if err := s.fileManagerTaskAction(abortID, "pause"); err != nil {
		t.Fatal(err)
	}
	p.release <- struct{}{}
	waitFileManagerTask(t, s, 0, "paused")
	checkpoint := filepath.Join(p.hostRoot, "aborted", ".landremote-*.lrpart")
	sharingWait(t, "paused file to cancel", func() bool {
		found, _ := filepath.Glob(checkpoint)
		return len(found) == 1
	})
	if err := s.fileManagerTaskAction(abortID, "cancel"); err != nil {
		t.Fatal(err)
	}
	waitFileManagerTask(t, s, 0, "cancelled")
	sharingWait(t, "cancel removed checkpoint", func() bool {
		found, _ := filepath.Glob(checkpoint + "*")
		return len(found) == 0
	})
	if _, err := os.Stat(filepath.Join(p.hostRoot, "aborted", "sample.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled file was published: %v", err)
	}

	p.grant.Store(0)
	sharingWait(t, "host grant revoke", func() bool { return !s.fileManagerReady() })
	if _, err := call(transfer.DirRequest{Op: transfer.DirList}); !errors.Is(err, transfer.ErrPermissionDenied) {
		t.Fatalf("revoked list: %v", err)
	}
	p.grant.Store(2)
	sharingWait(t, "host grant restored", s.fileManagerReady)
	if err := s.fileManager().(*pairedTransferV2).dc.Close(); err != nil {
		t.Fatal(err)
	}
	sharingWait(t, "v2-only close", func() bool { return !s.fileManagerReady() && !p.host.fileManagerReady() })
	if !s.fileReady() || !p.host.fileReady() || s.ctx.Err() != nil || p.host.ctx.Err() != nil ||
		s.clipDC.ReadyState() != webrtc.DataChannelStateOpen || p.host.clipDC.ReadyState() != webrtc.DataChannelStateOpen {
		t.Fatal("closing v2 disrupted v1 sharing")
	}
}

func TestPairedTransferV2RootsWire(t *testing.T) {
	availability, err := json.Marshal(fileManagerControl{Op: "availability", Available: true})
	if err != nil || string(availability) != "{\"op\":\"availability\",\"available\":true}" {
		t.Fatalf("availability changed: %s", availability)
	}
	var legacy struct {
		Op        string
		Available bool
	}
	if decodeQtJSON(availability, &legacy) != nil || !legacy.Available {
		t.Fatal("legacy availability rejected")
	}
	b, _ := json.Marshal(fileManagerControl{Op: "roots", MultiDrive: true, Home: "C:/Users/test"})
	if decodeQtJSON(b, &legacy) == nil {
		t.Fatal("legacy decoder accepted roots")
	}
	v := &pairedTransferV2{epoch: &sharingEpoch{controller: true}}
	v.onControl(availability)
	v.onControl([]byte("{\"op\":\"roots\",\"multiDrive\":true,\"home\":\"C:/../bad\"}"))
	if v.remoteRoots() != nil {
		t.Fatal("unsafe home accepted")
	}
	v.onControl(b)
	if v.remoteRoots() == nil || v.remoteRoots().Home != "C:/Users/test" {
		t.Fatal("missing roots")
	}
	v.onControl([]byte("{\"op\":\"availability\"}"))
	if v.remoteRoots() != nil || v.peerAvailable.Load() {
		t.Fatal("roots survived revocation")
	}
}

// Only the temporary drive root receives a non-inheriting deny ACE.
// The read-only DOS attribute alone does not prevent directory writes.
func denyDriveRootCreation(t *testing.T, root string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(root, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA, AccessMode: windows.DENY_ACCESS,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid)},
	}}, old)
	if err != nil {
		t.Fatal(err)
	}
	set := func(d *windows.ACL) error {
		return windows.SetNamedSecurityInfo(root, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, d, nil)
	}
	if err := set(acl); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := set(old); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(root, "probe"), nil, 0600); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("root must reject file creation: %v", err)
	}
}

func TestPairedTransferV2MultiDrive(t *testing.T) {
	drives := transfer.DriveRoots{"C:": t.TempDir(), "D:": t.TempDir()}
	home := filepath.Join(drives["C:"], "Users", "test")
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	denyDriveRootCreation(t, drives["C:"])
	p := newFileManagerPairAt(t, home)
	s := p.controller
	host := p.host.fileManager().(*pairedTransferV2)
	p.grant.Store(0)
	sharingWait(t, "withdraw single-root grant", func() bool { return !s.fileManagerReady() })
	host.fileDrives.Store(&drives)
	p.grant.Store(2)
	sharingWait(t, "advertise test drives", func() bool { return s.fileManagerReady() && s.remoteFileRoots() != nil })
	for _, tc := range []struct{ in, want, parent string }{
		{"", "C:/Users/test", "C:/Users"}, {"C:/Users", "C:/Users", "C:"}, {"c:\\", "C:", "computer"}, {"computer", "computer", ""}, {"D:", "D:", "computer"},
	} {
		d, err := listRemoteFileManagerDir(t.Context(), "peer", tc.in, s.remoteFileRoots(), s.fileManagerDir)
		if err != nil || d.Path != tc.want || d.Parent != tc.parent || len(d.QuickRoots) != 5 {
			t.Fatalf("%q: %+v, %v", tc.in, d, err)
		}
		if d.QuickRoots[0].Path != "computer" || d.QuickRoots[1].Name != "主目录" || d.QuickRoots[3].Path != "C:/Users/test/Downloads" {
			t.Fatal(d.QuickRoots)
		}
		if tc.in == "computer" && (len(d.Entries) != 2 || d.Entries[0].Name != "C:" || d.Entries[1].Name != "D:") {
			t.Fatal(d.Entries)
		}
	}
	for _, q := range []transfer.DirRequest{
		{Op: transfer.DirMkdir, Path: "computer"}, {Op: transfer.DirDelete, Path: "computer"}, {Op: transfer.DirRename, Path: "computer", Destination: "C:/moved"},
		{Op: transfer.DirRename, Path: "C:/Users/test/Downloads", Destination: "D:/moved"}, {Op: transfer.DirDelete, Path: "C:"},
		{Op: transfer.DirList, Path: "Z:"}, {Op: transfer.DirList, Path: "C:/Users/../test"}, {Op: transfer.DirList, Path: "\\\\server\\share"}, {Op: transfer.DirList, Path: "D:/.landremote-secret"},
	} {
		if _, err := s.fileManagerDir(t.Context(), q); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
	src := filepath.Join(p.localRoot, "sample.bin")
	data := bytes.Repeat([]byte("LandRemote"), 1<<18)
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.enqueueFileManager("upload", []string{src}, "computer", transfer.ConflictRename); !errors.Is(err, transfer.ErrPermissionDenied) {
		t.Fatal(err)
	}
	for _, name := range []string{"computer", "C:", "D:/../file", "D:/.landremote-part", "\\\\?\\C:\\x"} {
		if err := s.enqueueFileManager("download", []string{name}, p.localRoot, transfer.ConflictRename); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	for _, tc := range []struct{ remote, dir string }{{"C:/Users/test/Downloads", downloads}, {"D:", drives["D:"]}} {
		t.Run(tc.remote[:1], func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(tc.dir, "sample.bin"), []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, direction := range []string{"upload", "download"} {
				source, dest, parent, want := src, tc.remote, tc.dir, tc.remote+"/sample (1).bin"
				if direction == "download" {
					source, dest, parent, want = want, p.localRoot, p.localRoot, "sample (1) (1).bin"
					if err := os.WriteFile(filepath.Join(parent, "sample (1).bin"), []byte("original"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				p.stall.Store(true)
				if err := s.enqueueFileManager(direction, []string{source}, dest, transfer.ConflictRename); err != nil {
					t.Fatal(err)
				}
				select {
				case <-p.entered:
				case <-time.After(8 * time.Second):
					t.Fatalf("%s failed to reach disk: %+v", direction, s.fileManagerTasks())
				}
				task := waitFileManagerTask(t, s, 0, "running")
				if err := s.fileManagerTaskAction(task.id, "pause"); err != nil {
					t.Fatal(err)
				}
				p.release <- struct{}{}
				waitFileManagerTask(t, s, 0, "paused")
				sharingWait(t, "checkpoint in target directory", func() bool {
					found, _ := filepath.Glob(filepath.Join(parent, ".landremote-*.lrpart.json"))
					if len(found) != 1 {
						return false
					}
					b, _ := os.ReadFile(found[0])
					var cp transfer.CheckpointRecord
					return json.Unmarshal(b, &cp) == nil && cp.ReceivedBytes > 0 && cp.ReceivedBytes < int64(len(data)) && (direction == "download" || cp.RelativePath == tc.remote+"/sample.bin")
				})
				if err := s.fileManagerTaskAction(task.id, "resume"); err != nil {
					t.Fatal(err)
				}
				done := waitFileManagerTask(t, s, 0, "complete")
				if done.ResolvedPath != want || done.ID != task.ID {
					t.Fatal(done)
				}
				local := filepath.Join(parent, filepath.Base(want))
				if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("%s: %d bytes, %v", direction, len(got), err)
				}
				if direction == "download" {
					if err := os.Remove(local); err != nil {
						t.Fatal(err)
					}
				}
				s.clearFileManagerTasks()
			}
			if err := s.enqueueFileManager("upload", []string{src}, tc.remote, transfer.ConflictSkip); err != nil {
				t.Fatal(err)
			}
			waitFileManagerTask(t, s, 0, "skipped")
			if got, err := os.ReadFile(filepath.Join(tc.dir, "sample.bin")); err != nil || string(got) != "original" {
				t.Fatal("skip replaced original", err)
			}
			s.clearFileManagerTasks()
		})
	}
	// A legacy controller still addresses the same profile with relative names.
	if _, err := s.fileManagerDir(t.Context(), transfer.DirRequest{Op: transfer.DirMkdir, Path: "legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := s.enqueueFileManager("upload", []string{src}, "legacy", transfer.ConflictOverwrite); err != nil {
		t.Fatal(err)
	}
	if got := waitFileManagerTask(t, s, 0, "complete"); got.ResolvedPath != "legacy/sample.bin" {
		t.Fatal(got)
	}
	if got, err := os.ReadFile(filepath.Join(home, "legacy", "sample.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("wrong legacy root", err)
	}
	if err := s.enqueueFileManager("download", []string{"legacy/sample.bin"}, p.localRoot, transfer.ConflictSkip); err != nil {
		t.Fatal(err)
	}
	waitFileManagerTask(t, s, 1, "skipped")
}
