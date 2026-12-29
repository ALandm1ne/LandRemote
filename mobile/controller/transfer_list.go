package controller

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"landremote/internal/transfer"
)

const (
	directoryTimeout = 10 * time.Second
	// Each native entry repeats its full path. Cap the aggregate bridge
	// payload independently of the wire's page and entry limits.
	maxDirectoryJSON = 8 << 20
	badDirectory     = `{"ok":false,"error":"invalid_response"}`
)

type transferEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
}

type transferListing struct {
	cancel context.CancelFunc
	id     uint64
	reply  chan transfer.DirResponse
}

func (t *transferControl) cancelListingLocked() {
	if t.listing != nil {
		t.listing.cancel()
	}
}

func (t *transferControl) directoryReply(b []byte) {
	kind, id, err := transfer.InspectV2(b)
	if err != nil || kind != transfer.DirResponseFrame {
		return
	}
	// An invalid reply has RequestID zero. Fail its waiter promptly without
	// disclosing the offending payload, and ignore stale or duplicate IDs.
	reply, err := transfer.DecodeDirResponse(b)
	if err != nil {
		reply = transfer.DirResponse{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if l := t.listing; l != nil && l.id == id {
		l.id = 0
		l.reply <- reply
	}
}

func (t *transferControl) directoryPage(ctx context.Context, l *transferListing, q transfer.DirRequest) (transfer.DirResponse, string) {
	t.mu.Lock()
	if !t.readyLocked() || ctx.Err() != nil {
		t.mu.Unlock()
		return transfer.DirResponse{}, transferUnavailable
	}
	t.dirID++
	l.id, q.RequestID = t.dirID, t.dirID
	dc := t.dc
	t.mu.Unlock()
	b, err := transfer.EncodeDirRequest(q)
	if err != nil {
		return transfer.DirResponse{}, invalid
	}
	if dc.Send(b) != nil {
		return transfer.DirResponse{}, transferUnavailable
	}
	select {
	case <-ctx.Done():
		return transfer.DirResponse{}, transferUnavailable
	case r := <-l.reply:
		if r.RequestID != q.RequestID || r.Path != "" || q.Offset+len(r.Entries) > transfer.MaxDirEntries ||
			r.NextOffset != 0 && r.NextOffset < q.Offset+len(r.Entries) {
			return transfer.DirResponse{}, badDirectory
		}
		return r, ""
	}
}

func (t *transferControl) listDir(dir string) (result string) {
	t.mu.Lock()
	if !t.readyLocked() {
		t.mu.Unlock()
		return transferUnavailable
	}
	if t.listing != nil {
		t.mu.Unlock()
		return busy
	}
	ctx, cancel := context.WithTimeout(t.ctx, directoryTimeout)
	l := &transferListing{cancel: cancel, reply: make(chan transfer.DirResponse, 1)}
	t.listing = l
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.listing = nil
		if !t.readyLocked() || ctx.Err() == context.Canceled {
			result = transferUnavailable
		} else if ctx.Err() == context.DeadlineExceeded {
			result = `{"ok":false,"error":"transfer_timeout"}`
		}
		t.mu.Unlock()
		cancel()
	}()

	// Availability can arrive before the optional roots announcement. Probe
	// the virtual drive list first, then fall back for profile-only hosts.
	q := transfer.DirRequest{Op: transfer.DirList, Path: dir, Limit: transfer.MaxDirPageSize}
	if dir == "" {
		q.Path = transfer.Computer
	}
	var out strings.Builder
	out.WriteString(`{"ok":true,"entries":[`)
	var last string
	var drives bool
	for {
		r, failure := t.directoryPage(ctx, l, q)
		if failure != "" {
			return failure
		}
		if q.Path == transfer.Computer && q.Offset == 0 {
			t.mu.Lock()
			drives = t.multi
			t.mu.Unlock()
			// On a profile-only host "computer" can be a real folder.
			// DecodeDirResponse permits a colon only for a drive selector.
			drives = drives || len(r.Entries) > 0 && strings.HasSuffix(r.Entries[0].Name, ":")
			if dir == "" && !drives && (r.Error == "" || r.Error == transfer.ErrNotFound || r.Error == transfer.ErrInvalidName) {
				q.Path = ""
				continue
			}
		}
		if r.Error != "" {
			// DecodeDirResponse accepts only fixed protocol error codes.
			return `{"ok":false,"error":"` + string(r.Error) + `"}`
		}
		for _, e := range r.Entries {
			child := e.Name
			if q.Path != "" && !drives {
				child = q.Path + "/" + e.Name
			}
			path, err := transfer.ParseManagerPath(child, drives)
			drive := path.Drive != "" && path.Rel == ""
			if err != nil || path.String() != child || drive != drives || e.Name <= last {
				return badDirectory
			}
			entry, _ := json.Marshal(transferEntry{e.Name, child, e.IsDir, e.Size, e.ModTime.UTC().Format(time.RFC3339Nano)})
			if last != "" {
				out.WriteByte(',')
			}
			if out.Len()+len(entry)+2 > maxDirectoryJSON {
				return `{"ok":false,"error":"limit_exceeded"}`
			}
			out.Write(entry)
			last = e.Name
		}
		if r.NextOffset == 0 {
			out.WriteString("]}")
			return out.String()
		}
		q.Offset = r.NextOffset
	}
}
