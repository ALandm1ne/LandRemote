package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"

	"landremote/internal/transfer"
)

type listingChannel struct {
	transferChannel
	send func([]byte) error
}

func (c listingChannel) Send(b []byte) error { return c.send(b) }
func (listingChannel) SendText(string) error { return nil }

func listControl(t *testing.T, handle func(*transferControl, transfer.DirRequest) error) *transferControl {
	t.Helper()
	files := newTransferControl(t.Context(), "test")
	t.Cleanup(files.close)
	files.bound = func() bool { return true }
	files.available = true
	files.dc = listingChannel{send: func(b []byte) error {
		q, err := transfer.DecodeDirRequest(b)
		if err != nil || q.Op != transfer.DirList || q.RequestID == 0 {
			t.Errorf("invalid list request %+v, %v", q, err)
			return transfer.ErrInvalidRequest
		}
		return handle(files, q)
	}}
	return files
}

func listReply(t *testing.T, files *transferControl, r transfer.DirResponse) {
	t.Helper()
	b, err := transfer.EncodeDirResponse(r)
	if err != nil {
		t.Fatal(err)
	}
	files.onMessage(webrtc.DataChannelMessage{Data: b})
}

func TestTransferListDrivesAndFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	drives := transfer.DriveRoots{"D:": dir, "C:": dir}
	files := listControl(t, func(files *transferControl, q transfer.DirRequest) error {
		listReply(t, files, drives.Do(q))
		return nil
	})
	client := &Client{foreground: true, sink: &videoSink{control: true, transfer: files}}
	// Before receiving the roots control message, availability is enough
	// to discover drives by probing the virtual directory.
	var r struct {
		OK      bool            `json:"ok"`
		Entries []transferEntry `json:"entries"`
	}
	got := client.Request(`{"command":"transfer_list_dir"}`)
	if json.Unmarshal([]byte(got), &r) != nil || !r.OK || len(r.Entries) != 2 ||
		!r.Entries[0].IsDir || r.Entries[0].Path != "C:" || r.Entries[1].Path != "D:" {
		t.Fatal(got)
	}
	files.onControl(transfer.ControlV2{Op: "roots", MultiDrive: true})
	got = client.Request(`{"command":"transfer_list_dir","path":"d:/"}`)
	if json.Unmarshal([]byte(got), &r) != nil || !r.OK || len(r.Entries) != 1 ||
		r.Entries[0].IsDir || r.Entries[0].Path != "D:/report.txt" || r.Entries[0].Size != 6 {
		t.Fatal(got)
	}
	if _, err := time.Parse(time.RFC3339Nano, r.Entries[0].ModTime); err != nil {
		t.Fatal(got, err)
	}
}

func TestTransferListProfileFallback(t *testing.T) {
	dir := t.TempDir()
	profile, err := transfer.NewDirService(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer profile.Close()
	files := listControl(t, func(files *transferControl, q transfer.DirRequest) error {
		listReply(t, files, profile.Do(q))
		return nil
	})
	if got := files.listDir(""); got != `{"ok":true,"entries":[]}` {
		t.Fatal(got)
	}
	// An actual folder named computer in a legacy profile must remain
	// reachable and must not replace the profile root.
	if err := os.Mkdir(filepath.Join(dir, "computer"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "computer", "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for parent, path := range map[string]string{"": "computer", "computer": "computer/child"} {
		var r struct{ Entries []transferEntry }
		got := files.listDir(parent)
		if json.Unmarshal([]byte(got), &r) != nil || len(r.Entries) != 1 || r.Entries[0].Path != path {
			t.Fatal(got)
		}
	}
}

func TestTransferListPagination(t *testing.T) {
	var first uint64
	files := listControl(t, func(files *transferControl, q transfer.DirRequest) error {
		if q.Path != "C:/folder" {
			t.Fatal(q)
		}
		r := transfer.DirResponse{RequestID: q.RequestID}
		if first == 0 {
			if q.Offset != 0 {
				t.Fatal(q)
			}
			first = q.RequestID
			// A skipped unreadable entry can advance the cursor beyond
			// the number of entries in the response.
			r.NextOffset = 2
			r.Entries = []transfer.DirEntry{{Name: "a", IsDir: true}}
		} else {
			if q.Offset != 2 || q.RequestID == first {
				t.Fatal(q)
			}
			listReply(t, files, transfer.DirResponse{RequestID: first, Error: transfer.ErrPermissionDenied})
			r.Entries = []transfer.DirEntry{{Name: "b", Size: 9, ModTime: time.Unix(1, 123).UTC()}}
		}
		listReply(t, files, r)
		listReply(t, files, r) // duplicate must not block the channel callback
		return nil
	})
	want := `{"ok":true,"entries":[{"name":"a","path":"C:/folder/a","is_dir":true,"size":0,"mod_time":"0001-01-01T00:00:00Z"},` +
		`{"name":"b","path":"C:/folder/b","is_dir":false,"size":9,"mod_time":"1970-01-01T00:00:01.000000123Z"}]}`
	if got := files.listDir("C:/folder"); got != want {
		t.Fatal(got)
	}
}

func TestTransferListRejectsBadReplies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response transfer.DirResponse
		want     string
	}{
		{"private", transfer.DirResponse{Error: "C:/private/file"}, badDirectory},
		{"escape", transfer.DirResponse{Entries: []transfer.DirEntry{{Name: "../file"}}}, badDirectory},
		{"drive-in-folder", transfer.DirResponse{Entries: []transfer.DirEntry{{Name: "D:", IsDir: true}}}, badDirectory},
		{"cursor", transfer.DirResponse{NextOffset: 1, Entries: []transfer.DirEntry{{Name: "b"}}}, badDirectory},
		{"duplicate", transfer.DirResponse{Entries: []transfer.DirEntry{{Name: "a"}}}, badDirectory},
		{"denied", transfer.DirResponse{Error: transfer.ErrPermissionDenied}, `{"ok":false,"error":"permission_denied"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := listControl(t, func(files *transferControl, q transfer.DirRequest) error {
				r := tc.response
				if q.Offset == 0 {
					r = transfer.DirResponse{Entries: []transfer.DirEntry{{Name: "a"}}, NextOffset: 1}
				}
				r.RequestID = q.RequestID
				listReply(t, files, r)
				return nil
			})
			if got := files.listDir("C:/folder"); got != tc.want {
				t.Fatal(got)
			}
		})
	}
	files := listControl(t, func(*transferControl, transfer.DirRequest) error { return errors.New("C:/private/file") })
	if got := files.listDir("C:"); got != transferUnavailable {
		t.Fatal(got)
	}
}

func TestTransferListCancellationAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := listControl(t, func(*transferControl, transfer.DirRequest) error { return nil })
		done := make(chan string, 1)
		go func() { done <- files.listDir("C:") }()
		synctest.Wait()
		if got := files.listDir("D:"); got != busy {
			t.Fatal(got)
		}
		files.onControl(transfer.ControlV2{Op: "availability", Available: false})
		files.onControl(transfer.ControlV2{Op: "availability", Available: true})
		if got := <-done; got != transferUnavailable {
			t.Fatal(got)
		}
		if got := files.listDir("C:"); got != `{"ok":false,"error":"transfer_timeout"}` {
			t.Fatal(got)
		}
	})
}

func TestTransferListBoundsExpandedPaths(t *testing.T) {
	// Each reply is wire-sized, but repeating the directory in every child
	// path can make the native response much larger than all pages combined.
	dir := strings.Repeat(strings.Repeat("d", 220)+"/", 18) + "folder"
	files := listControl(t, func(files *transferControl, q transfer.DirRequest) error {
		r := transfer.DirResponse{RequestID: q.RequestID, NextOffset: q.Offset + 96}
		for i := q.Offset; i < r.NextOffset; i++ {
			r.Entries = append(r.Entries, transfer.DirEntry{Name: fmt.Sprintf("%05d", i)})
		}
		listReply(t, files, r)
		return nil
	})
	if got := files.listDir(dir); got != `{"ok":false,"error":"limit_exceeded"}` {
		t.Fatalf("unexpected result with %d bytes", len(got))
	}
}
