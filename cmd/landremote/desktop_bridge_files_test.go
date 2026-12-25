package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"landremote/internal/transfer"
)

func TestDesktopBridgeFileManagerRequests(t *testing.T) {
	id := strings.Repeat("a", 64)
	local := filepath.Join(t.TempDir(), "文件.txt")
	for _, tc := range []struct {
		op         string
		fields     map[string]any
		invalidKey string
		invalid    any
	}{
		{"file-manager-list-local", map[string]any{"path": ""}, "path", nil},
		{"file-manager-list-remote", map[string]any{"deviceId": id, "path": ""}, "deviceId", strings.ToUpper(id)},
		{"file-manager-mkdir", map[string]any{"deviceId": id, "path": "Downloads/新建"}, "path", ""},
		{"file-manager-rename", map[string]any{"deviceId": id, "path": "Downloads/旧", "destination": "Downloads/新", "conflictPolicy": "rename"}, "conflictPolicy", "merge"},
		{"file-manager-delete", map[string]any{"deviceId": id, "path": "Downloads/旧", "recursive": false}, "recursive", nil},
		{"file-manager-upload", map[string]any{"deviceId": id, "localPaths": []string{local}, "remoteDir": "", "conflictPolicy": "overwrite"}, "localPaths", []string{"relative.txt"}},
		{"file-manager-download", map[string]any{"deviceId": id, "remotePaths": []string{"Downloads/文件.txt"}, "localDir": filepath.Dir(local), "conflictPolicy": "skip"}, "remotePaths", []string{""}},
		{"file-manager-task-action", map[string]any{"deviceId": id, "transferId": uint64(18446744073709551615), "action": "resume"}, "action", "restart"},
		{"file-manager-clear-tasks", map[string]any{"deviceId": id}, "deviceId", nil},
	} {
		t.Run(tc.op, func(t *testing.T) {
			m := tc.fields
			m["v"], m["op"] = 1, tc.op
			parse := func() (desktopRequest, bool) {
				line, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				return parseDesktopRequest(line)
			}
			q, ok := parse()
			if !ok || q.Op != tc.op || q.Version != 1 || q.FileManager == nil {
				t.Fatal("valid request rejected")
			}
			if tc.op == "file-manager-task-action" && q.FileManager.id != ^uint64(0) {
				t.Fatal("transfer ID lost precision")
			}
			m["surplus"] = ""
			if _, ok := parse(); ok {
				t.Fatal("unknown field accepted")
			}
			delete(m, "surplus")
			m["v"] = 2
			if _, ok := parse(); ok {
				t.Fatal("unsupported protocol accepted")
			}
			m["v"], m[tc.invalidKey] = 1, tc.invalid
			if _, ok := parse(); ok {
				t.Fatal("invalid field accepted")
			}
		})
	}
}

func TestDesktopBridgeFileManagerLocalListing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	for _, dir := range []string{"Desktop", "Downloads", "Documents"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "文件.txt"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".landremote-private.lrpart"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	b := &desktopBridge{dir: home}
	t.Cleanup(b.Close)
	barrier := make(chan struct{})
	release := sync.OnceFunc(func() { close(barrier) })
	defer release()
	b.fileManagerTail[0] = barrier
	q, ok := parseDesktopRequest([]byte(`{"v":1,"op":"file-manager-list-local","path":""}`))
	if !ok {
		t.Fatal("invalid fixture")
	}
	r := b.handle(t.Context(), q)
	if !r.OK || r.Code != fileManagerPending || r.FileManagerDir != nil || r.FileManagerResult != nil {
		t.Fatalf("expected an asynchronous acknowledgement: %+v", r)
	}
	if r := b.handle(t.Context(), desktopRequest{Op: "snapshot"}); r.FileManagerDir != nil || r.FileManagerResult != nil {
		t.Fatal("snapshot reported a directory operation still waiting to run")
	}
	release()
	job := b.fileManagerJobs[0]
	select {
	case <-job.finished:
	case <-job.ctx.Done():
		t.Fatal(job.ctx.Err())
	}
	r = b.handle(t.Context(), desktopRequest{Op: "snapshot"})
	d := r.FileManagerDir
	if r.FileManagerResult == nil || r.FileManagerResult.Op != q.Op || !r.FileManagerResult.OK ||
		d == nil || d.Side != "local" || d.Path != home || d.Parent != filepath.Dir(home) || d.Truncated ||
		len(d.QuickRoots) != 5 || len(d.Entries) != 4 {
		t.Fatalf("unexpected directory response: %+v %+v", r.FileManagerResult, d)
	}
	if last := d.Entries[3]; last.Name != "文件.txt" || last.Size != 4 || last.IsDir {
		t.Fatalf("unexpected file metadata: %+v", last)
	}
	if r.FileManager == nil || r.FileManager.Available || r.FileManager.Tasks == nil {
		t.Fatalf("unexpected session snapshot: %+v", r.FileManager)
	}
	r = b.handle(t.Context(), desktopRequest{Op: "snapshot"})
	if r.FileManagerDir != nil || r.FileManagerResult != nil {
		t.Fatal("directory response delivered twice")
	}

	q, ok = parseDesktopRequest([]byte(fmt.Sprintf(`{"v":1,"op":"file-manager-list-remote","deviceId":"%s","path":""}`, strings.Repeat("b", 64))))
	if !ok {
		t.Fatal("invalid remote fixture")
	}
	r = b.handle(t.Context(), q)
	if r.OK || r.Code != "file-manager-unavailable" || len(b.fileManagerJobs) != 0 {
		t.Fatal("remote listing admitted without an authorized viewer")
	}
}

func TestDesktopBridgeFileManagerRemotePagination(t *testing.T) {
	offset := 0
	call := func(_ context.Context, q transfer.DirRequest) (transfer.DirResponse, error) {
		if q.Op != transfer.DirList || q.Path != `Downloads\子目录` || q.Offset != offset || q.Limit != transfer.MaxDirPageSize {
			t.Fatalf("unexpected directory request: %+v", q)
		}
		page := make([]transfer.DirEntry, q.Limit)
		for i := range page {
			page[i].Name = fmt.Sprintf("%04d.txt", offset+i)
		}
		offset += len(page)
		return transfer.DirResponse{Entries: page, NextOffset: offset}, nil
	}
	listing, err := listRemoteFileManagerDir(t.Context(), "peer", `Downloads\子目录`, nil, call)
	if err != nil || listing == nil {
		t.Fatalf("remote list failed: %v", err)
	}
	if listing.Path != "Downloads/子目录" || listing.Parent != "Downloads" ||
		listing.DeviceID != "peer" || listing.Side != "remote" || !listing.Truncated ||
		len(listing.Entries) != fileManagerListLimit || offset != fileManagerListLimit {
		t.Fatalf("unexpected listing: entries=%d offset=%d", len(listing.Entries), offset)
	}
	repeat := func(_ context.Context, q transfer.DirRequest) (transfer.DirResponse, error) {
		return transfer.DirResponse{Entries: []transfer.DirEntry{{Name: "file.txt"}}, NextOffset: 1}, nil
	}
	if _, err := listRemoteFileManagerDir(t.Context(), "peer", "", nil, repeat); !errors.Is(err, transfer.ErrInvalidRequest) {
		t.Fatalf("repeated cursor accepted: %v", err)
	}
}

func TestDesktopBridgeFileManagerComputer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	parse := func(p string) bool {
		b, err := json.Marshal(map[string]any{"v": 1, "op": "file-manager-list-local", "path": p})
		if err != nil {
			t.Fatal(err)
		}
		_, ok := parseDesktopRequest(b)
		return ok
	}
	if !parse("computer") {
		t.Fatal("computer rejected")
	}
	d, err := listLocalFileManagerDir(t.Context(), "computer")
	if err != nil {
		t.Fatal(err)
	}
	if d.Side != "local" || d.Path != "computer" || d.Parent != "" || len(d.Entries) == 0 || len(d.QuickRoots) != 5 {
		t.Fatalf("%+v", d)
	}
	for i, name := range []string{"此电脑", "用户目录", "桌面", "下载", "文档"} {
		if d.QuickRoots[i].Name != name || i == 0 && d.QuickRoots[i].Path != "computer" || i == 1 && d.QuickRoots[i].Path != home || i >= 2 && !filepath.IsAbs(d.QuickRoots[i].Path) {
			t.Fatal(d.QuickRoots)
		}
	}
	root := "/"
	input := root
	if filepath.Separator == '\\' {
		for _, bad := range []string{"1:", "c:relative", "\\\\host\\share", "\\\\?\\C:\\dir", "\\\\.\\device", "C:/../dir", "D:/.landremote-test"} {
			if parse(bad) {
				t.Errorf("accepted %q", bad)
			}
		}
		input = strings.ToUpper(filepath.VolumeName(home))
		root = input + "\\"
		if !parse("C:") || !parse("c:\\") {
			t.Fatal("drive selector rejected")
		}
	}
	found := false
	for i, e := range d.Entries {
		if !e.IsDir || i > 0 && d.Entries[i-1].Name >= e.Name {
			t.Fatal(d.Entries)
		}
		if e.Name == input {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing %q in %+v", input, d.Entries)
	}
	for _, p := range []string{strings.ToLower(input), root} {
		got, err := listLocalFileManagerDir(t.Context(), p)
		if err != nil || got.Path != root || got.Parent != "computer" || len(got.QuickRoots) != 5 {
			t.Fatalf("%q: %+v, %v", p, got, err)
		}
	}
}

func TestDesktopBridgeFileManagerDefaultRoots(t *testing.T) {
	for _, tc := range []struct {
		roots *fileManagerRoots
		want  string
	}{
		{nil, ""}, {&fileManagerRoots{}, "computer"}, {&fileManagerRoots{Home: "D:/profile"}, "D:/profile"},
	} {
		d, err := listRemoteFileManagerDir(t.Context(), "peer", "", tc.roots, func(_ context.Context, q transfer.DirRequest) (transfer.DirResponse, error) {
			if q.Path != tc.want {
				t.Fatalf("request %q, want %q", q.Path, tc.want)
			}
			return transfer.DirResponse{}, nil
		})
		if err != nil || d.Path != tc.want || tc.roots == nil && (d.Parent != "" || d.QuickRoots != nil) {
			t.Fatalf("listing %+v, %v", d, err)
		}
	}
}
