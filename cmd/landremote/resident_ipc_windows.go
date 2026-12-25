//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func stateHash(dir string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dir))))
	return fmt.Sprintf("%x", sum[:8])
}

func residentMutexName(dir string) *uint16 {
	name, _ := windows.UTF16PtrFromString(`Local\LandRemoteApp-` + stateHash(dir))
	return name
}

func residentLock(dir string, show bool) (func(), bool, error) {
	name := residentMutexName(dir)
	h, e := windows.CreateMutex(nil, false, name)
	if errors.Is(e, windows.ERROR_ACCESS_DENIED) {
		// CreateMutex requests full access to existing objects. A protected
		// SYSTEM mutex still reserves this device for the resident worker.
		probe, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
		if err == nil {
			windows.CloseHandle(probe)
			return nil, true, nil
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil, true, nil
		}
	}
	if errors.Is(e, windows.ERROR_ALREADY_EXISTS) {
		if h != 0 {
			windows.CloseHandle(h)
		}
		if show {
			msg := registerMsg("LandRemoteShowMainWindow_" + stateHash(dir))
			postMessage.Call(0xffff, msg, 0, 0)
		}
		return nil, true, nil
	}
	if e != nil {
		return nil, false, e
	}
	return func() { windows.CloseHandle(h) }, false, nil
}

func statusPipe(dir string) string { return `\\.\pipe\LandRemote-status-` + stateHash(dir) }

type statusQuery struct {
	Redact, Refresh bool
	Version         int `json:",omitempty"` // absent for the legacy text RPC
}
type queryReply struct {
	Lines    []string
	Complete bool
}

// Read-only local status RPC: a CLI query must not evict the resident device's
// WSS. Restrict the pipe to the logged-in SID and reject network logons.
func serveResidentStatus(ctx context.Context, dir string, tracker func() *PeerStatusTracker) (func(), error) {
	u, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return nil, e
	}
	ln, e := winio.ListenPipe(statusPipe(dir), &winio.PipeConfig{SecurityDescriptor: "D:P(D;;GA;;;NU)(A;;GA;;;" + u.User.Sid.String() + ")"})
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				var q statusQuery
				if json.NewDecoder(io.LimitReader(c, 64)).Decode(&q) != nil {
					return
				}
				t := tracker()
				var rows []PeerStatus
				var complete bool
				if t != nil {
					if q.Refresh {
						wait, cancel := context.WithTimeout(ctx, time.Second)
						err := t.refreshNow(wait)
						cancel()
						if err != nil {
							return
						}
					}
					rows, complete = t.Snapshot()
				}
				if ctx.Err() != nil {
					return
				}
				enc := json.NewEncoder(c)
				switch q.Version {
				case statusJSONVersion:
					_ = enc.Encode(makeStatusSnapshot(rows, complete))
				case 0:
					reply := queryReply{Complete: complete}
					for _, p := range rows {
						reply.Lines = append(reply.Lines, peerSummary(p, q.Redact))
					}
					_ = enc.Encode(reply)
				}
			}(c)
		}
	}()
	return func() { cancel(); ln.Close(); wg.Wait() }, nil
}

func residentStatusQuery(ctx context.Context, o residentOptions, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	q := statusQuery{Redact: o.redact || o.jsonStatus, Refresh: true}
	if o.jsonStatus {
		q.Version = statusJSONVersion
	}
	for {
		c, e := winio.DialPipeContext(ctx, statusPipe(o.dir))
		if e != nil {
			return errors.New("resident status unavailable")
		}
		dl, _ := ctx.Deadline()
		c.SetDeadline(dl)
		var reply queryReply
		var snapshot statusSnapshot
		e = json.NewEncoder(c).Encode(q)
		q.Refresh = false
		if e == nil {
			dec := json.NewDecoder(io.LimitReader(c, 1<<20))
			if o.jsonStatus {
				e = dec.Decode(&snapshot)
			} else {
				e = dec.Decode(&reply)
			}
		}
		c.Close()
		if e != nil {
			return errors.New("resident status query failed")
		}
		complete := reply.Complete
		if o.jsonStatus {
			// A legacy resident ignores Version and returns Lines. Never infer
			// identity or readiness from that text, or fall back to a new WSS.
			if snapshot.Version != statusJSONVersion || snapshot.Devices == nil {
				return errors.New("resident does not support paired-status JSON v1")
			}
			complete = snapshot.Complete
		}
		if !complete && sleepContext(ctx, 150*time.Millisecond) {
			continue
		}
		if o.jsonStatus {
			return snapshot.writeResult(out)
		}
		for _, line := range reply.Lines {
			fmt.Fprintln(out, line)
		}
		if !complete {
			return errStatusIncomplete
		}
		if len(reply.Lines) == 0 {
			fmt.Fprintln(out, "No paired hosts.")
		}
		return nil
	}
}
