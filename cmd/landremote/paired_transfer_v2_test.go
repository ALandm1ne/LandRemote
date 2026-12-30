//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
	"landremote/internal/clipboardwire"
	"landremote/internal/displayobserve"
	"landremote/internal/dropwire"
	"landremote/internal/input"
	"landremote/internal/rendezvous"
	"landremote/internal/transfer"
	"landremote/internal/windrop"
	"landremote/internal/wintransfer"
)

// The first input read lies strictly between preview and confirmation.
type checkpointSelectionInput struct {
	input  *bytes.Buffer
	before func()
}

func (r *checkpointSelectionInput) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.input.Read(p)
}

func TestCheckpointCleanupFreshManager(t *testing.T) {
	for _, direction := range []string{"upload", "download"} {
		t.Run(direction, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			home, local := t.TempDir(), t.TempDir()
			source, dest := filepath.Join(local, "sample.bin"), "work"
			src, root := source, home
			if direction == "download" {
				source, dest = "sample.bin", filepath.Join(local, "work")
				src, root = filepath.Join(home, source), local
			}
			dir := filepath.Join(root, "work")
			must(os.Mkdir(dir, 0700))
			data := bytes.Repeat([]byte("LandRemote checkpoint test\n"), 1<<17)
			must(os.WriteFile(src, data, 0600))
			must(os.WriteFile(filepath.Join(dir, "completed.bin"), []byte("keep"), 0600))

			artifacts := func(stage string, wantCount int) int64 {
				t.Helper()
				names, err := filepath.Glob(filepath.Join(dir, ".landremote-*"))
				must(err)
				var size int64
				for _, name := range names {
					info, err := os.Stat(name)
					must(err)
					size += info.Size()
				}
				t.Logf("%s: %d artifacts, %d bytes", stage, len(names), size)
				if len(names) != wantCount {
					t.Fatalf("%s: got %d artifacts, want %d", stage, len(names), wantCount)
				}
				return size
			}
			start := func(counter uint64, pause bool) *fileManagerTestPair {
				t.Helper()
				p := newFileManagerPairAt(t, home)
				v := p.controller.fileManager().(*pairedTransferV2)
				v.mu.Lock()
				v.nextID = counter
				v.mu.Unlock()
				p.stall.Store(pause)
				must(p.controller.enqueueFileManager(direction, []string{source}, dest, transfer.ConflictRename))
				return p
			}
			artifacts("initial", 0)
			old := start(100, true)
			select {
			case <-old.entered:
			case <-time.After(8 * time.Second):
				t.Fatal("did not reach receiver barrier")
			}
			task := waitFileManagerTask(t, old.controller, 0, "running")
			must(old.controller.fileManagerTaskAction(task.id, "pause"))
			old.releaseReceiver(t)
			waitFileManagerTask(t, old.controller, 0, "paused")
			found, err := filepath.Glob(filepath.Join(dir, ".landremote-*.lrpart"))
			must(err)
			if len(found) != 1 {
				t.Fatalf("got %d paused partials, want one", len(found))
			}
			part := found[0]
			meta := part + ".json"
			record, err := os.ReadFile(meta)
			must(err)
			var cp transfer.CheckpointRecord
			must(json.Unmarshal(record, &cp))
			if cp.TransferID != task.id || cp.ReceivedBytes <= 0 || cp.ReceivedBytes >= cp.TotalSize {
				t.Fatalf("invalid saved prefix after receiver close: %+v", cp)
			}
			size := artifacts("paused", 2)
			old.controller.close()
			old.host.close()
			if artifacts("disconnected", 2) != size {
				t.Fatal("checkpoint changed after pause")
			}

			fresh := start(200, false)
			done := waitFileManagerTask(t, fresh.controller, 0, "complete")
			fresh.controller.close()
			fresh.host.close()
			if task.id == done.id || artifacts("fresh task complete", 2) != size {
				t.Fatal("fresh task adopted old checkpoint")
			}
			prefix, err := os.ReadFile(part)
			must(err)
			verifyFile := func(name string, want []byte) {
				t.Helper()
				got, err := os.ReadFile(name)
				must(err)
				if !bytes.Equal(got, want) {
					t.Fatalf("unexpected contents in %s", filepath.Base(name))
				}
			}
			verifyFile(meta, record)
			verifyFile(filepath.Join(dir, "sample.bin"), data)
			service, err := transfer.NewDirService(root)
			must(err)
			defer service.Close()
			rename := transfer.DirRequest{Op: transfer.DirRename, Path: "work", Destination: "moved"}
			if service.Do(rename).Error == "" {
				t.Fatal("reserved files did not block rename")
			}

			drive := filepath.VolumeName(dir)
			scope := checkpointScope{home, drive, drive + "\\"}
			allowed := scope
			authorize := func(d string) (checkpointScope, error) {
				if allowed.drive != d {
					return checkpointScope{}, transfer.ErrPermissionDenied
				}
				return allowed, nil
			}
			run := func(interactive bool, input string, before func()) (bool, error) {
				t.Helper()
				var out bytes.Buffer
				reader := &checkpointSelectionInput{bytes.NewBufferString(input), before}
				err := cleanupCheckpoints(t.Context(), dir, interactive, reader, &out, authorize)
				listed := bytes.Contains(out.Bytes(), []byte("[1]"))
				if !listed && before != nil {
					t.Fatalf("missing preview: %s (%v)", out.String(), err)
				}
				return listed, err
			}
			const yes = "1\nDELETE 1\n"
			if listed, err := run(false, yes, nil); err != nil || !listed {
				t.Fatalf("dry listing: listed=%v err=%v", listed, err)
			}
			for _, input := range []string{"", "\n", "0\n", "1\n", "1\nDELETE 1", "1\nno\n"} {
				_, err := run(true, input, nil)
				must(err)
				verifyFile(meta, record)
				verifyFile(part, prefix)
			}
			for _, changed := range []checkpointScope{{}, {t.TempDir(), drive, scope.root}} {
				if _, err := run(true, yes, func() { allowed = changed }); !errors.Is(err, transfer.ErrPermissionDenied) {
					t.Fatalf("changed authority: %v", err)
				}
				allowed = scope
			}
			reject := func() {
				t.Helper()
				if listed, err := run(true, yes, nil); err != nil || listed {
					t.Fatalf("unverified checkpoint offered for disposal: listed=%v err=%v", listed, err)
				}
			}
			for _, file := range []string{part, meta} {
				var writer *os.File
				_, err := run(true, yes, func() {
					var openErr error
					writer, openErr = os.OpenFile(file, os.O_RDWR, 0)
					must(openErr)
				})
				if err == nil {
					t.Fatal("disposed of a busy checkpoint")
				}
				reject()
				must(writer.Close())
				original, err := os.ReadFile(file)
				must(err)
				_, err = run(true, yes, func() {
					must(os.Rename(file, file+".saved"))
					must(os.WriteFile(file, original, 0600))
				})
				if err == nil {
					t.Fatal("accepted replacement identity")
				}
				verifyFile(file, original)
				must(os.Remove(file))
				must(os.Rename(file+".saved", file))
				link := filepath.Join(root, "linked")
				must(os.Link(file, link))
				reject()
				must(os.Remove(link))
				corrupt := bytes.Clone(original)
				corrupt[0] ^= 1
				must(os.WriteFile(file, corrupt, 0600))
				reject()
				verifyFile(file, corrupt)
				must(os.WriteFile(file, original, 0600))
			}
			var forged transfer.CheckpointRecord
			must(json.Unmarshal(record, &forged))
			forged.RelativePath = "../sample.bin"
			b, err := json.Marshal(forged)
			must(err)
			must(os.WriteFile(meta, b, 0600))
			reject()
			must(os.WriteFile(meta, record, 0600))
			verifyFile(part, prefix)
			if artifacts("rejected selections", 2) != size {
				t.Fatal("preview altered checkpoint")
			}
			_, err = run(true, yes, nil)
			must(err)
			artifacts("confirmed", 0)
			if r := service.Do(rename); r.Error != "" {
				t.Fatal(r.Error)
			}
			verifyFile(filepath.Join(root, "moved", "completed.bin"), []byte("keep"))
			verifyFile(filepath.Join(root, "moved", "sample.bin"), data)
		})
	}
}

type fileManagerTestPair struct {
	host, controller         *sharingEpoch
	hostRoot, localRoot      string
	grant                    atomic.Uint64
	entered, release, closed chan struct{}
	stall                    atomic.Bool
}

// The upload sender can report paused before the remote disk worker has
// replaced its sidecar. Reading it then can deny the rename on Windows.
func (p *fileManagerTestPair) releaseReceiver(t *testing.T) {
	t.Helper()
	p.release <- struct{}{}
	select {
	case <-p.closed:
	case <-time.After(8 * time.Second):
		t.Fatal("paused receiver did not release its storage context")
	}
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
	return newFileManagerPairWithGeometry(t, home, nil)
}

func newFileManagerPairWithGeometry(t *testing.T, home string, geometry func() dropGeometry) *fileManagerTestPair {
	t.Helper()
	p := &fileManagerTestPair{hostRoot: home, localRoot: t.TempDir(),
		entered: make(chan struct{}, 1), release: make(chan struct{}, 1), closed: make(chan struct{}, 1)}
	p.grant.Store(1)
	backend := func(root string) *sharingBackend {
		b, _, store := loopSharing(t)
		b.legacy = false
		b.fileProfile = func() (string, error) { return root, nil }
		b.storage = func() (transfer.FileStore, func(func() error) error, func() error, error) {
			calls := 0
			stalled := false
			return store, func(op func() error) error {
					calls++
					if calls == 16 && p.stall.CompareAndSwap(true, false) {
						stalled = true
						p.entered <- struct{}{}
						select {
						case <-p.release:
						case <-t.Context().Done():
						}
					}
					return op()
				}, func() error {
					if stalled {
						p.closed <- struct{}{}
					}
					return nil
				}, nil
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
	if geometry != nil {
		p.host.localGeometry = geometry
		p.host.backend.native = true
	}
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

func TestFileManagerClearPreservesFailedCheckpoint(t *testing.T) {
	p := newFileManagerTestPair(t)
	s := p.controller
	source := filepath.Join(p.hostRoot, "sample.bin")
	if err := os.WriteFile(source, bytes.Repeat([]byte("checkpoint"), 1<<18), 0600); err != nil {
		t.Fatal(err)
	}
	p.stall.Store(true)
	if err := s.enqueueFileManager("download", []string{"sample.bin"}, p.localRoot, transfer.ConflictRename); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("download did not reach the receiver")
	}
	id := waitFileManagerTask(t, s, 0, "running").id
	act := func(action string) {
		t.Helper()
		if err := s.fileManagerTaskAction(id, action); err != nil {
			t.Fatal(err)
		}
	}
	act("pause")
	p.releaseReceiver(t)
	waitFileManagerTask(t, s, 0, "paused")
	// A missing source fails the next attempt before the receiver reopens its partial.
	sharingWait(t, "release source", func() bool { return os.Remove(source) == nil })
	act("resume")
	failed := waitFileManagerTask(t, s, 0, "failed")
	pattern := filepath.Join(p.localRoot, ".landremote-*.lrpart*")
	files, err := filepath.Glob(pattern)
	if err != nil || len(files) != 2 || failed.checkpoint.TransferID != id {
		t.Fatalf("missing partial or metadata: %v, %v", files, err)
	}
	s.clearFileManagerTasks()
	if tasks := s.fileManagerTasks(); len(tasks) != 1 || tasks[0].id != id ||
		tasks[0].State != "failed" || tasks[0].discard || tasks[0].checkpoint.TransferID != id {
		t.Fatalf("clear changed failed task: %+v", tasks)
	}
	for _, path := range files {
		if info, err := os.Stat(path); err != nil || info.Size() == 0 {
			t.Fatalf("checkpoint lost: %s, %v", path, err)
		}
	}
	act("cancel")
	waitFileManagerTask(t, s, 0, "cancelled")
	if files, err := filepath.Glob(pattern); err != nil || len(files) != 0 {
		t.Fatalf("discard left checkpoint: %v, %v", files, err)
	}
	s.clearFileManagerTasks()
	if tasks := s.fileManagerTasks(); len(tasks) != 0 {
		t.Fatalf("cancelled task retained: %+v", tasks)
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
	p.releaseReceiver(t)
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
	failed := waitFileManagerTask(t, s, 2, "failed")
	s.clearFileManagerTasks()
	if tasks := s.fileManagerTasks(); len(tasks) != 1 || tasks[0].id != failed.id || tasks[0].State != "failed" {
		t.Fatalf("expected only the failed task: %+v", tasks)
	}
	if err := s.fileManagerTaskAction(failed.id, "cancel"); err != nil {
		t.Fatal(err)
	}
	waitFileManagerTask(t, s, 0, "cancelled")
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
	p.releaseReceiver(t)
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
				p.releaseReceiver(t)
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

// In-memory ordered control and data channels let the actual task loop,
// receiver, sender and deadlines share synctest's monotonic clock.
type preparationChannel struct {
	peer   *pairedTransferV2
	text   func(fileManagerControl, string) bool
	binary func([]byte)
}

func (*preparationChannel) BufferedAmount() uint64               { return 0 }
func (*preparationChannel) SetBufferedAmountLowThreshold(uint64) {}
func (*preparationChannel) OnBufferedAmountLow(func())           {}
func (*preparationChannel) ReadyState() webrtc.DataChannelState  { return webrtc.DataChannelStateOpen }
func (*preparationChannel) Close() error                         { return nil }
func (d *preparationChannel) Send(b []byte) error {
	if d.binary != nil {
		d.binary(b)
	}
	d.peer.onMessage(webrtc.DataChannelMessage{Data: b})
	return nil
}
func (d *preparationChannel) SendText(s string) error {
	var c fileManagerControl
	if err := decodeQtJSON([]byte(s), &c); err != nil {
		return err
	}
	if d.text == nil || d.text(c, s) {
		d.peer.onControl([]byte(s))
	}
	return nil
}

type preparationSource struct {
	*bytes.Reader
	reads  chan struct{}
	closed chan struct{}
	seeks  int
}

func (s *preparationSource) Close() error { close(s.closed); return nil }
func (s *preparationSource) Seek(off int64, whence int) (int64, error) {
	s.seeks++
	return s.Reader.Seek(off, whence)
}
func (s *preparationSource) Read(buf []byte) (int, error) {
	if s.seeks == 1 && s.Len() > 0 {
		select {
		case <-s.closed:
			return 0, io.ErrClosedPipe
		case <-s.reads:
		}
		buf = buf[:1] // individual successful reads inside a single io.ReadFull
	}
	return s.Reader.Read(buf)
}

func TestDownloadPreparationDeadline(t *testing.T) {
	for _, mode := range []string{"advancing", "frozen", "total limit", "cancel and retry", "revoked", "rejected", "zero", "legacy host", "legacy controller", "late ack"} {
		t.Run(mode, func(t *testing.T) {
			dest := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				asUser := func(f func() error) error { return f() }
				manager := func(controller bool, dc fileManagerChannel) *pairedTransferV2 {
					prefs := new(peerPreferences)
					prefs.current.Store(&preferenceSnapshot{features: peerFeatures{Files: true}, changed: make(chan struct{})})
					backend := &sharingBackend{storage: func() (transfer.FileStore, func(func() error) error, func() error, error) {
						return nil, asUser, func() error { return nil }, nil
					}}
					s := &sharingEpoch{ctx: t.Context(), backend: backend, prefs: prefs, files: true, controller: controller, desktop: func() uint64 { return 1 }}
					s.active.Store(true)
					return newPairedTransferV2(s, dc)
				}
				toHost, toController := new(preparationChannel), new(preparationChannel)
				ctrl, host := manager(true, toHost), manager(false, toController)
				defer ctrl.close()
				defer host.close()
				toHost.peer, toController.peer = host, ctrl
				var pulls, stops, reports []fileManagerControl
				var lastReport time.Time
				var query transfer.ResumeQuery
				legacy := mode == "legacy host" || mode == "legacy controller" || mode == "late ack"
				toHost.text = func(c fileManagerControl, raw string) bool {
					switch c.Op {
					case "prepare_cap_v1":
						if raw != `{"op":"prepare_cap_v1"}` {
							t.Error(raw)
						}
						return mode != "legacy host" && mode != "legacy controller"
					case "pull", "pull_stop":
						if legacy {
							// The previous schema rejects any newly added keys.
							var old struct {
								Op             string
								TransferID     uint64
								RemotePath     string
								ConflictPolicy transfer.ConflictPolicy
								Cancel         bool
							}
							if decodeQtJSON([]byte(raw), &old) != nil {
								t.Errorf("legacy packet changed: %s", raw)
							}
						}
						if c.Op == "pull" {
							pulls = append(pulls, c)
						} else {
							stops = append(stops, c)
						}
					}
					return true
				}
				toController.text = func(c fileManagerControl, raw string) bool {
					switch c.Op {
					case "prepare_ack_v1":
						if c.TransferID != 0 {
							return true
						}
						if raw != `{"op":"prepare_ack_v1"}` {
							t.Error(raw)
						}
						return mode != "late ack"
					case "prepare_progress_v1":
						if legacy || time.Since(lastReport) < time.Second || len(reports) > 0 && reports[len(reports)-1].Hashed >= c.Hashed {
							t.Errorf("unexpected progress: %+v", c)
						}
						lastReport = time.Now()
						reports = append(reports, c)
					}
					return true
				}
				firstChunk := make(chan struct{})
				toController.binary = func(b []byte) {
					switch k, _, _ := transfer.InspectV2(b); k {
					case transfer.ResumeChunkFrame:
						if mode == "advancing" {
							select {
							case <-firstChunk:
							case <-ctrl.ctx.Done():
							}
						}
					case transfer.ResumeQueryFrame:
						if decodeQtJSON(b[10:], &query) != nil {
							t.Error("invalid resume query")
						}
						if got := (*transfer.Sender)(host.sender).Snapshot().BytesTransferred; got != 0 || ctrl.snapshot()[0].BytesTransferred != 0 {
							t.Error("prehash counted as transferred payload")
						}
					}
				}
				if mode == "legacy controller" {
					// Old controllers never send a capability request.
					ctrl.peerAvailable.Store(true)
				} else if err := host.control(fileManagerControl{Op: "availability", Available: true}); err != nil {
					t.Fatal(err)
				}
				go ctrl.runReceiver()
				go ctrl.runTasks()
				paths := []string{"sample.bin"}
				if mode == "rejected" {
					host.epoch.active.Store(false)
				}
				if mode == "frozen" {
					paths = append(paths, "next.bin")
				}
				if err := ctrl.enqueue("download", paths, dest, transfer.ConflictRename); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if len(pulls) != 1 || (pulls[0].Attempt == "") != legacy {
					t.Fatal(pulls)
				}
				if mode == "rejected" {
					if ctrl.snapshot()[0].State != "failed" || len(host.pulls) != 0 {
						t.Fatal("rejected pull waited for a preparation timeout")
					}
					return
				}
				a, remote := ctrl.download, <-host.pulls
				if err := host.acknowledgePull(remote); err != nil {
					t.Fatal(err)
				}
				if mode == "late ack" {
					ctrl.onControl([]byte(`{"op":"prepare_ack_v1"}`))
					if !ctrl.prepareEnabled.Load() || a.attempt != "" {
						t.Fatal("late ACK changed active pull")
					}
				}
				data := []byte("12345")
				switch mode {
				case "total limit":
					data = bytes.Repeat([]byte("a"), 32)
				case "zero":
					data = nil
				}
				src := &preparationSource{Reader: bytes.NewReader(data), reads: make(chan struct{}, len(data)), closed: make(chan struct{})}
				done := make(chan error, 1)
				go func() {
					q := transfer.ResumeQuery{TransferID: remote.id, FileID: 1, RelativePath: "sample.bin",
						TotalSize: int64(len(data)), ConflictPolicy: transfer.ConflictRename}
					_, err := host.sendSource(remote, q, src, asUser)
					done <- err
				}()
				synctest.Wait()
				advance := func(d time.Duration) {
					time.Sleep(d) // advance virtual time with all I/O at a read barrier
					synctest.Wait()
				}
				read := func() {
					src.reads <- struct{}{}
					synctest.Wait()
				}
				want := "failed"
				switch mode {
				case "advancing":
					for i := range data {
						advance(30 * time.Second)
						read()
						if i < 4 && (a.hashed != int64(i+1) || a.progress.BytesTransferred != 0 || a.phase != downloadPreparing) {
							t.Fatalf("read %d: hashed=%d phase=%d progress=%+v", i+1, a.hashed, a.phase, a.progress)
						}
					}
					if a.phase != downloadTransferring || a.progress.BytesTransferred != 0 || a.updated.Sub(a.prepStart) != 150*time.Second {
						t.Fatal("first valid query did not start a fresh transfer clock")
					}
					advance(119 * time.Second)
					if a.ctx.Err() != nil {
						t.Fatal("preparation consumed transfer idle time")
					}
					close(firstChunk)
					synctest.Wait()
					want = "complete"
				case "zero":
					want = "complete"
				case "frozen":
					read()
					read()
					read()
					advance(time.Second)
					if len(reports) != 2 || a.hashed != 3 {
						t.Fatalf("not coalesced: %+v", reports)
					}
					stamp := a.lastAdvance
					advance(time.Minute)
					for _, change := range []func(*fileManagerControl){
						func(c *fileManagerControl) { c.Hashed = 0 },
						func(c *fileManagerControl) { c.Hashed = 2 },
						func(c *fileManagerControl) { c.Hashed = 3 },
						func(c *fileManagerControl) { c.Hashed = c.Total + 1 },
						func(c *fileManagerControl) { c.Total++ },
						func(c *fileManagerControl) { c.TransferID += 2 },
						func(c *fileManagerControl) { c.Attempt = operationID() },
					} {
						msg := reports[1]
						msg.Hashed = 4
						change(&msg)
						ctrl.advancePreparation(msg)
					}
					if a.lastAdvance != stamp || a.hashed != 3 {
						t.Fatal("invalid progress refreshed deadline")
					}
					advance(time.Minute)
					if a.ctx.Err() != nil {
						t.Fatal("timed out at exactly 120s")
					}
					advance(time.Second)
					if len(pulls) != 2 || ctrl.snapshot()[1].State != "running" {
						t.Fatal("next task did not start")
					}
				case "total limit":
					for range 29 {
						advance(time.Minute)
						read()
					}
					if a.hashed != 29 || a.ctx.Err() != nil {
						t.Fatal("premature timeout", a.hashed)
					}
					advance(time.Minute)
				case "revoked":
					read()
					if err := host.control(fileManagerControl{Op: "availability", Available: false}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					want = "paused"
				case "cancel and retry":
					read()
					if err := ctrl.taskAction(a.id, "pause"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if err := ctrl.taskAction(a.id, "resume"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					next, nextRemote := ctrl.download, <-host.pulls
					if next.id != a.id || next.attempt == a.attempt || len(stops) != 1 {
						t.Fatal("reused attempt")
					}
					// The old host query can arrive after re-pull but before
					// the new sender takes over the ordered channel.
					stale, err := json.Marshal(transfer.ResumeQuery{TransferID: a.id, FileID: 1, RelativePath: "sample.bin",
						TotalSize: int64(len(data)), ConflictPolicy: transfer.ConflictRename, FinalSHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
					if err != nil {
						t.Fatal(err)
					}
					ctrl.onMessage(webrtc.DataChannelMessage{Data: fileManagerPacket(transfer.ResumeQueryFrame, a.id, stale)})
					synctest.Wait()
					if err := host.acknowledgePull(nextRemote); err != nil {
						t.Fatal(err)
					}
					ctrl.advancePreparation(reports[0])
					host.handlePull(stops[0])
					if next.hashed != 0 || nextRemote.ctx.Err() != nil || next.phase != downloadPreparing || !next.acknowledged {
						t.Fatal("stale query, progress or stop applied")
					}
					if err := ctrl.taskAction(a.id, "cancel"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if len(stops) != 2 || !stops[1].Cancel || stops[1].Attempt != next.attempt || nextRemote.ctx.Err() == nil {
						t.Fatal(stops)
					}
					want = "cancelled"
				default:
					read()
					advance(121 * time.Second)
					if len(reports) != 0 || ctrl.snapshot()[0].Error != errLegacyDownloadTimeout.Error() {
						t.Fatal("lost legacy timeout")
					}
				}
				if task := ctrl.snapshot()[0]; task.State != want {
					t.Fatalf("task=%+v want %s", task, want)
				}
				if err := <-done; (err == nil) != (want == "complete") {
					t.Fatal("sender result", err)
				}
				select {
				case <-src.closed:
				default:
					t.Fatal("source left open")
				}
				a.finish(transfer.ResumeResult{}, errFileManagerFailed)
				if len(a.finished) != 0 {
					t.Fatal("duplicate terminal outcome")
				}
				if want == "complete" {
					got, err := os.ReadFile(filepath.Join(dest, "sample.bin"))
					if err != nil || !bytes.Equal(got, data) || query.FinalSHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) ||
						a.phase != downloadTransferring || len(stops) != 0 || len(data) == 0 && len(reports) != 0 {
						t.Fatalf("query=%+v reports=%v destination=%q err=%v", query, reports, got, err)
					}
				} else if len(stops) == 0 || stops[0].Attempt != a.attempt {
					t.Fatal("missing bound stop", stops)
				}
			})
		})
	}
}

// Only the shell, target application and pinned directory are simulated.
// Both ordered WebRTC channels, the viewer queue, sender, receiver, geometry
// history, grant checks, metadata binding and virtual stream are live.
type sessionDiskDrop struct {
	store *loopFileStore
}

func (d sessionDiskDrop) Validate() error { return nil }
func (d sessionDiskDrop) Create(f transfer.OfferFile) (*transfer.Incoming, error) {
	return d.store.Create(d.store.dir, f)
}
func (d sessionDiskDrop) Finish() error { return nil }
func (d sessionDiskDrop) Abort() error  { return nil }

func TestPairedTransferDropRoutes(t *testing.T) {
	const (
		directory = wintransfer.DropTargetDirectory
		downloads = wintransfer.DropTargetFallbackDownloads
	)
	for _, tc := range []struct {
		name                                     string
		target                                   wintransfer.TargetDisposition
		unavailable, busy, reject, stale, secure bool
		multipage, staleAtBegin                  bool
		disk                                     wintransfer.DropTargetClassification
		begin                                    uint32
	}{
		{name: "Explorer", target: wintransfer.TargetDirectory, disk: directory},
		{name: "OLE", target: wintransfer.TargetOLECandidate, begin: 1},
		{name: "OLE_multipage", target: wintransfer.TargetOLECandidate, begin: 1, multipage: true},
		{name: "OLE_rejected_no_disk_retry", target: wintransfer.TargetOLECandidate, begin: 1, reject: true},
		{name: "OLE_unavailable", target: wintransfer.TargetOLECandidate, unavailable: true, disk: downloads},
		{name: "OLE_prepare_busy", target: wintransfer.TargetOLECandidate, busy: true, disk: downloads},
		{name: "unregistered", target: wintransfer.TargetNoCompatibleApplication, disk: downloads},
		{name: "DPI_changed_during_lookup", target: wintransfer.TargetDirectory, stale: true},
		{name: "DPI_changed_during_OLE_prepare", target: wintransfer.TargetOLECandidate, staleAtBegin: true},
		{name: "desktop_revoked_during_lookup", target: wintransfer.TargetOLECandidate, secure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video := dropGeometry{input.Rect{X: 4, Y: 8, Width: 640, Height: 360}, 1920, 1080}
			pair := newFileManagerPairWithGeometry(t, t.TempDir(), func() dropGeometry { return video })
			host := pair.host.fileManager().(*pairedTransferV2).dropHost
			viewer := pair.controller.fileManager().(*pairedTransferV2).dropViewer
			if host == nil || viewer == nil {
				t.Fatal("missing paired drop handlers")
			}
			driver := new(oleTestDriver)
			if tc.busy {
				driver.prepare = func(windrop.PrepareRequest) error { return windrop.ErrBusy }
			}
			if tc.reject {
				driver.begin = func(context.Context, windrop.PrepareRequest) (windrop.Result, error) {
					return windrop.Result{State: dropwire.StateRejected, Route: dropwire.RouteVirtualOLE, EvidenceFlags: dropwire.EvidenceEnteredOLE}, nil
				}
			}
			var dpi atomic.Uint32
			dpi.Store(100)
			if tc.staleAtBegin {
				driver.prepare = func(windrop.PrepareRequest) error {
					dpi.Store(150)
					return nil
				}
			}
			var lookups, claims atomic.Uint32
			tickets := wintransfer.NewTicketStore(nil, host.pub.epoch, host.authorize)
			defer tickets.Close()
			dest := &loopFileStore{dir: pair.hostRoot}
			host.routes.Store(&dropRoutes{
				driver: driver, ready: func() bool { return !tc.unavailable },
				primary: func(dropGeometry) (displayobserve.TopologyPath, bool) {
					return displayobserve.TopologyPath{IsPrimary: true, DPIPercent: dpi.Load()}, true
				},
				observe: tickets.ObservePrepare,
				recheck: func(*wintransfer.FrameDropTarget) error { return nil },
				resolve: func(p dropwire.Prepare, ready bool) (*wintransfer.FrameDropTarget, error) {
					lookups.Add(1)
					x, y, err := host.pub.history.MapPoint(p.Identity(host.pub.epoch), p.X, p.Y)
					if err != nil || x != 1919 || y != 1079 {
						t.Errorf("resolved point=(%d,%d) err=%v", x, y, err)
						return nil, wintransfer.ErrStaleDropGeometry
					}
					if tc.stale {
						dpi.Store(150)
					}
					if tc.secure {
						pair.grant.Store(0)
					}
					target := &wintransfer.FrameDropTarget{Hit: 1, Root: 2, X: x, Y: y}
					target.Window, target.ProcessID = 3, 4
					target.Route, err = wintransfer.PlanFrameDrop(tc.target, ready, true)
					return target, err
				},
				claim: func(target *wintransfer.FrameDropTarget, g wintransfer.DirectoryGrant, m clipboardwire.FileOffer, o transfer.Offer) (transfer.ReceiveTransaction, error) {
					claims.Add(1)
					want, err := wintransfer.TicketOffer(g.Prepare, m)
					if err != nil || target.Route != tc.disk || o.TransferID != want.TransferID || o.TargetKind != transfer.DropTicket || o.HasDropPoint || o.DestDir != "" ||
						len(o.Files) != 1 || o.Files[0] != want.Files[0] {
						t.Errorf("unexpected disk claim for route %s: %+v (%v)", target.Route, o, err)
						return nil, wintransfer.ErrDropTicket
					}
					return sessionDiskDrop{dest}, nil
				},
			})
			sharingWait(t, "versioned geometry", func() bool {
				viewer.mu.Lock()
				defer viewer.mu.Unlock()
				return viewer.remote != nil && viewer.remote.dropGeometry == video
			})
			src := filepath.Join(pair.localRoot, "item.bin")
			payload := bytes.Repeat([]byte("ticket-data"), 85000)
			if err := os.WriteFile(src, payload, 0600); err != nil {
				t.Fatal(err)
			}
			paths := []string{src}
			if tc.multipage {
				// Force several v1 offer pages with short UTF-16 names. The
				// app reads the last file before asking for the first.
				for i := range 80 {
					path := filepath.Join(pair.localRoot, fmt.Sprintf("%02d-%s", i, strings.Repeat("文", 65)))
					if err := os.WriteFile(path, []byte{byte(i)}, 0600); err != nil {
						t.Fatal(err)
					}
					paths = append(paths, path)
				}
			}
			pair.controller.viewerFiles(paths, true, 643, 367)
			want := "complete"
			if tc.reject || tc.stale || tc.staleAtBegin || tc.secure {
				want = "failed"
			}
			sharingWait(t, "terminal drop result", func() bool {
				p := pair.controller.status()
				return p != nil && !p.Active && pair.controller.sending.Load() == nil
			})
			if p := pair.controller.status(); p.State != want || lookups.Load() == 0 || driver.started.Load() != tc.begin {
				t.Fatalf("result=%+v want=%s lookups=%d Begin=%d", p, want, lookups.Load(), driver.started.Load())
			}
			if driver.request.Load() != nil && driver.request.Load().Current() {
				t.Fatal("virtual source survived teardown")
			}
			if tc.multipage && len(driver.request.Load().Offer.Entries) != len(paths) {
				t.Fatal("lost file metadata across offer pages")
			}
			files, err := os.ReadDir(pair.hostRoot)
			if err != nil {
				t.Fatal(err)
			}
			if tc.disk == "" {
				if claims.Load() != 0 || len(files) != 0 {
					t.Fatal("unexpected disk delivery")
				}
			} else {
				got, err := os.ReadFile(filepath.Join(pair.hostRoot, "item.bin"))
				if err != nil || !bytes.Equal(got, payload) || claims.Load() != 1 || len(files) != 1 {
					t.Fatalf("disk transaction failed, claims=%d files=%d err=%v", claims.Load(), len(files), err)
				}
			}
			op := host.active.Load()
			if op == nil || host.prepare(op.binding.Prepare) == nil {
				t.Fatal("drop prepare replay succeeded")
			}
		})
	}
}

func TestPairedTransferDropTicketAdmission(t *testing.T) {
	s := newSharingEpoch(t.Context(), nativeSharing(), preferencesFor(t.TempDir(), strings.Repeat("a", 64)),
		func() uint64 { return 1 }, false, true, false)
	s.active.Store(true)
	defer s.close()
	v := &pairedTransferV2{epoch: s, ctx: s.ctx, stop: s.stop}
	h := newPairedDropHost(v)
	s.transferV2, v.dropHost = v, h
	d := dropDisplay{dropGeometry: dropGeometry{input.Rect{Width: 800, Height: 600}, 800, 600}, desktop: 1}
	var sample dropGeometryMessage
	h.pub.publish(d, func(b string) error { return json.Unmarshal([]byte(b), &sample) })
	p := dropwire.Prepare{TransferID: 3, SourceGrant: 1, TargetGrant: sample.GeometryRevision,
		SourceID: sample.GeometryRevision, GeometryRevision: sample.GeometryRevision, CaptureSerial: sample.Serial,
		AllowedRoutes: dropwire.RouteDirectory | dropwire.RouteVirtualOLE, AllowedEffects: dropwire.EffectCopy}
	o := transfer.Offer{TargetKind: transfer.DropTicket, TransferID: 3,
		Files: []transfer.OfferFile{{FileID: 1, Name: "report.txt", Size: 7}}}
	if err := p.BindOffer(dropMetadata(clipboardwire.Ref{Origin: [16]byte{9}, UpdateID: 3, Generation: 1}, o.Files)); err != nil {
		t.Fatal(err)
	}
	tickets := wintransfer.NewTicketStore(nil, h.pub.epoch, h.authorize)
	defer tickets.Close()
	h.routes.Store(&dropRoutes{observe: func(g wintransfer.DirectoryGrant) error {
		// The other SCTP channel can submit its ticket before ObservePrepare
		// returns. It must not be able to consume or cancel this reservation.
		if tx, err := s.BeginReceive(o); tx != nil || !errors.Is(err, wintransfer.ErrDropTicket) {
			t.Fatal("ticket claimed before the reservation", err)
		}
		return tickets.ObservePrepare(g)
	}})
	if err := h.prepare(p); !errors.Is(err, wintransfer.ErrDropTicket) {
		t.Fatal("accepted a ticket before negotiation", err)
	}
	v.onControl([]byte(`{"op":"drop_cap_v1"}`))
	if err := h.prepare(p); err != nil {
		t.Fatal(err)
	}
	g := h.active.Load().binding
	if !h.authorize(g) {
		t.Fatal("valid reservation unavailable")
	}
	legacy := transfer.Offer{TransferID: 5, TargetKind: transfer.Drop, HasDropPoint: true}
	if _, err := (pairedTicketStore{tickets}).Resolve(legacy); !errors.Is(err, wintransfer.ErrStaleDropGeometry) {
		t.Fatal("physical coordinates bypassed ticket validation", err)
	}
	if _, err := tickets.Resolve(transfer.Offer{TransferID: 3, TargetKind: transfer.Downloads}); !errors.Is(err, wintransfer.ErrDropTicket) {
		t.Fatal("reserved ID reused for Downloads", err)
	}
	o.Files[0].Size++
	if tx, err := s.BeginReceive(o); tx != nil || !errors.Is(err, dropwire.ErrInvalidFrame) || h.authorize(g) {
		t.Fatal("metadata substitution did not revoke the reservation", err)
	}
	o.Files[0].Size--
	if _, err := s.BeginReceive(o); !errors.Is(err, wintransfer.ErrDropTicket) {
		t.Fatal("ticket replay accepted", err)
	}
}

func TestDropGeometryRetiredSample(t *testing.T) {
	s := &sharingEpoch{controller: true}
	v := &pairedTransferV2{epoch: s, ctx: t.Context()}
	v.dropViewer = &pairedDropViewer{v: v}
	s.transferV2 = v
	s.receiveGeometry([]byte(`{"epoch":7,"geometryRevision":1,"serial":1}`))
	retired := s.remoteGeometry.Load()
	s.receiveGeometry([]byte(`{"epoch":7,"geometryRevision":2,"serial":2}`))
	if retired == nil || s.remoteGeometry.Load() == retired {
		t.Fatal("versioned invalidation was lost")
	}
	if _, _, point := retired.mapPoint(1, 2); !point || v.dropViewer.point != nil {
		t.Fatal("retired point could become an unpositioned file send")
	}
	current := s.remoteGeometry.Load()
	s.receiveGeometry([]byte(`{"width":100,"height":100}`))
	if s.remoteGeometry.Load() != current {
		t.Fatal("unversioned geometry replaced a negotiated sample")
	}
}

func TestDropGeometryRevision(t *testing.T) {
	p := newDropPublisher()
	d := dropDisplay{dropGeometry: dropGeometry{input.Rect{X: 10, Y: 20, Width: 300, Height: 200}, 600, 400}, desktop: 7}
	var m dropGeometryMessage
	send := func(b string) error { return json.Unmarshal([]byte(b), &m) }
	p.publish(d, send)
	original := m
	req := dropwire.Prepare{SourceID: m.GeometryRevision, GeometryRevision: m.GeometryRevision, CaptureSerial: m.Serial, X: 10, Y: 20}
	if m.GeometryRevision == 0 || p.validate(d, req) != nil {
		t.Fatal("current revision rejected")
	}
	for _, bad := range []dropwire.Prepare{
		{SourceID: req.SourceID, GeometryRevision: 0, CaptureSerial: req.CaptureSerial, X: 10, Y: 20},
		{SourceID: req.SourceID, GeometryRevision: req.GeometryRevision, CaptureSerial: req.CaptureSerial + 1, X: 10, Y: 20},
		{SourceID: req.SourceID, GeometryRevision: req.GeometryRevision, CaptureSerial: req.CaptureSerial, X: 9, Y: 20},
	} {
		if p.validate(d, bad) == nil {
			t.Fatalf("accepted invalid geometry %+v", bad)
		}
	}
	changed := d
	changed.Width = 900
	p.publish(changed, func(string) error { return io.ErrClosedPipe })
	if p.history.Current(req.Identity(m.Epoch)) {
		t.Fatal("old revision survived failed geometry send")
	}
	p.publish(changed, send)
	if m.GeometryRevision <= original.GeometryRevision || !errors.Is(p.validate(d, req), wintransfer.ErrStaleDropGeometry) {
		t.Fatal("resolution change did not invalidate old point")
	}
	if !p.history.Current(dropwire.CaptureIdentity{SessionEpoch: m.Epoch, SourceID: m.GeometryRevision,
		GeometryRevision: m.GeometryRevision, CaptureSerial: m.Serial}) {
		t.Fatal("delayed validation retired a newer revision")
	}
	p.publish(d, send)
	if p.validate(d, req) == nil {
		t.Fatal("A-B-A replay accepted")
	}
	req.GeometryRevision, req.SourceID, req.CaptureSerial = m.GeometryRevision, m.GeometryRevision, m.Serial
	p.publish(dropDisplay{}, send)
	if m.dropGeometry != (dropGeometry{}) || p.history.Current(req.Identity(m.Epoch)) {
		t.Fatal("secure desktop retained geometry")
	}
}
