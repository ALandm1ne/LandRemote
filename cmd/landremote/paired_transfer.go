package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/pion/webrtc/v4"
	"landremote/internal/clipboardwire"
	"landremote/internal/transfer"
)

// SCTP BufferedAmount tracks the local network queue. A second, bounded
// window tracks chunks consumed by the remote disk worker. Even a stalled
// disk leaves room on this ordered stream for opposite-direction replies.
const diskWindowChunks = transfer.DiskWindowChunks

type diskCredit struct {
	ID     uint64 `json:"id"`
	Chunks uint64 `json:"chunks"`
}
type sendWindow struct {
	id       uint64
	ctx      context.Context
	cancel   context.CancelFunc
	grant    sharingGrant
	sent     uint64 // sender goroutine only
	consumed atomic.Uint64
	wake     chan struct{}
}

func (w *sendWindow) wait() error {
	for w.sent >= w.consumed.Load()+diskWindowChunks {
		select {
		case <-w.ctx.Done():
			return w.ctx.Err()
		case <-w.wake:
		}
	}
	return w.ctx.Err()
}

type fileTransport struct {
	*webrtc.DataChannel
	session *sharingEpoch
}

func (t fileTransport) Send(b []byte) error {
	k, _, err := transfer.Inspect(b)
	if err != nil {
		return err
	}
	switch k {
	case transfer.OfferPage, transfer.Data, transfer.Done:
		w := t.session.sending.Load()
		if w == nil || !w.grant.sameFiles(t.session.grant()) || w.ctx.Err() != nil {
			return errSharingUnavailable
		}
		if k == transfer.Data {
			if e := w.wait(); e != nil {
				return e
			}
			if !w.grant.sameFiles(t.session.grant()) {
				return errSharingUnavailable
			}
			w.sent++
		}
	}
	return t.DataChannel.Send(b)
}

func (t fileTransport) OnBufferedAmountLow(n uint64, f func()) {
	t.SetBufferedAmountLowThreshold(n)
	t.DataChannel.OnBufferedAmountLow(f)
}
func (g sharingGrant) sameFiles(other sharingGrant) bool {
	return g.Files && other.Files && g.desktop == other.desktop && g.fileRevision == other.fileRevision
}
func (s *sharingEpoch) bindTransfer(d *webrtc.DataChannel) {
	s.fileDC = d
	t := fileTransport{d, s}
	s.sender = transfer.NewSender(t)
	var receiving sharingGrant
	s.receiver = transfer.NewReceiver(t, s, func(o transfer.Offer) error {
		if !receiving.sameFiles(s.grant()) {
			return errSharingUnavailable
		}
		if o.TargetKind == transfer.Clipboard {
			if !s.clipboard || o.TransferID>>63 != 1 {
				return errSharingUnavailable
			}
			var total int64
			for _, f := range o.Files {
				if f.Size > clipboardStageLimit-total {
					return errors.New("clipboard file list too large")
				}
				total += f.Size
			}
		}
		s.currentOffer = o
		s.mu.Lock()
		s.latestID = o.TransferID
		s.mu.Unlock()
		return nil
	})
	// The disk worker serializes receiver frames. Replies travel directly to
	// Sender.Handle on the SCTP reader, independently of filesystem latency.
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer func() {
			if err := s.receiver.TerminalDisconnect(); err != nil {
				// Never log the underlying errors, which may contain paths.
				fmt.Fprintf(os.Stderr, "transfer cleanup encountered an error unremoved_temp=%t local_close_failed=%t\n",
					errors.Is(err, transfer.ErrTempUnremoved), errors.Is(err, transfer.ErrTempClose))
			}
		}()
		var firstGrant sharingGrant
		var current, chunks uint64
		for {
			if current != 0 && (s.cancelReceive.Load() == current || !firstGrant.sameFiles(s.grant())) {
				_ = s.receiver.Cancel()
				s.currentOffer = transfer.Offer{}
				current = 0
			}
			select {
			case <-s.checkReceive:
				continue
			case <-s.ctx.Done():
				return
			case f := <-s.incoming:
				k, id, _ := transfer.Inspect(f.data)
				if k == transfer.OfferPage && current == 0 {
					current = id
					firstGrant = f.grant
					chunks = 0
				}
				receiving = firstGrant
				if k != transfer.OfferPage && k != transfer.Cancelled && !firstGrant.sameFiles(s.grant()) {
					_ = s.receiver.Cancel()
					s.currentOffer = transfer.Offer{}
					current = 0
					continue
				}
				err := s.receiver.Handle(f.data)
				if k == transfer.Data && err == nil {
					chunks++
					if chunks%(diskWindowChunks/2) == 0 {
						b, _ := json.Marshal(diskCredit{id, chunks})
						_ = d.SendText(string(b))
					}
				}
				p := s.receiver.Snapshot()
				if k == transfer.Done && err == nil && p.TransferID == id && p.State == "complete" {
					s.stage(firstGrant)
				}
				if id == current && (err != nil || k == transfer.Cancelled || (p.TransferID == id && (p.State == "complete" || p.State == "failed"))) {
					current = 0
					s.currentOffer = transfer.Offer{}
				}
			}
		}
	}()
	d.OnMessage(func(m webrtc.DataChannelMessage) {
		if m.IsString {
			if len(m.Data) > 256 {
				return
			}
			var credit diskCredit
			if json.Unmarshal(m.Data, &credit) == nil && credit.ID != 0 {
				if w := s.sending.Load(); w != nil && w.id == credit.ID {
					w.consumed.Store(credit.Chunks)
					select {
					case w.wake <- struct{}{}:
					default:
					}
				}
			} else {
				s.receiveGeometry(m.Data)
			}
			return
		}
		k, id, e := transfer.Inspect(m.Data)
		if e != nil {
			return
		}
		own := (id&1 == 1) == s.controller
		if own {
			switch k {
			case transfer.Accepted, transfer.Rejected, transfer.Ack, transfer.Completed, transfer.Cancelled:
				_ = s.sender.Handle(m.Data)
				if k == transfer.Cancelled {
					if w := s.sending.Load(); w != nil && w.id == id {
						w.cancel()
					}
				}
			}
			return
		}
		switch k {
		case transfer.OfferPage, transfer.Data, transfer.Done, transfer.Cancelled:
			select {
			case s.incoming <- clipFrame{m.Data, s.grant()}:
			case <-s.ctx.Done():
			default:
				// A bounded receiver that cannot keep up ends the file channel.
				// Input and media continue on their existing SCTP/RTP paths.
				s.stop()
				_ = d.Close()
			}
		}
	})
}

func (s *sharingEpoch) fileReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grant().Files && s.fileDC != nil && s.fileDC.ReadyState() == webrtc.DataChannelStateOpen
}

type viewerFileRequest struct {
	paths      []string
	point      bool
	x, y       int32
	preference *preferenceSnapshot
}

func (s *sharingEpoch) viewerFiles(paths []string, point bool, x, y int32) {
	select {
	case s.viewerRequests <- viewerFileRequest{paths, point, x, y, s.prefs.current.Load()}:
	default:
	}
}
func (s *sharingEpoch) runViewerFiles() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case req := <-s.viewerRequests:
			if req.preference == s.prefs.current.Load() {
				s.handleViewerFiles(req)
			}
		}
	}
}
func (s *sharingEpoch) handleViewerFiles(req viewerFileRequest) {
	paths, point, x, y := req.paths, req.point, req.x, req.y
	if paths != nil {
		if point {
			x, y, point = s.remoteGeometry.Load().mapPoint(x, y)
		}
		_ = s.SendFiles(paths, transfer.Drop, "", point, x, y)
		return
	}
	g := s.grant()
	if g.Files {
		if paths := pickLocalFiles(s.ctx); len(paths) > 0 {
			_ = s.send(paths, transfer.Offer{TargetKind: transfer.Downloads}, nil, g)
		}
	}
}

var errTransferBusy = errors.New("sender busy")

func (s *sharingEpoch) SendFiles(paths []string, kind transfer.TargetKind, dir string, point bool, x, y int32) error {
	return s.send(paths, transfer.Offer{TargetKind: kind, DestDir: dir, HasDropPoint: point, DropX: x, DropY: y}, nil, s.grant())
}
func (s *sharingEpoch) send(paths []string, o transfer.Offer, entries []clipboardwire.FileEntry, g sharingGrant) error {
	if len(paths) == 0 || len(paths) > transfer.MaxFilesPerOffer || !g.sameFiles(s.grant()) {
		return errSharingUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sending.Load() != nil {
		return errTransferBusy
	}
	if s.closed || s.fileDC == nil || s.fileDC.ReadyState() != webrtc.DataChannelStateOpen {
		return errSharingUnavailable
	}
	if o.TransferID == 0 {
		s.next++
		o.TransferID = s.next << 1
		if s.controller {
			o.TransferID++
		}
	}
	paths = append([]string(nil), paths...)
	ctx, cancel := context.WithCancel(s.ctx)
	s.sending.Store(&sendWindow{id: o.TransferID, ctx: ctx, cancel: cancel, grant: g, wake: make(chan struct{}, 1)})
	s.latestID = o.TransferID
	s.sendStatus = transfer.Progress{TransferID: o.TransferID, Direction: "send", State: "preparing", FilesTotal: len(paths)}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer cancel()
		err := s.sendLocal(ctx, o, paths, entries, g)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.sending.Store(nil)
		if err != nil {
			s.sendStatus.State = "failed"
			s.sendStatus.Error = "文件传输失败"
			if ctx.Err() != nil {
				s.sendStatus.Error = "传输已取消"
			}
		}
	}()
	return nil
}
func (s *sharingEpoch) sendLocal(ctx context.Context, o transfer.Offer, paths []string, entries []clipboardwire.FileEntry, g sharingGrant) error {
	_, asUser, e := s.storage()
	if e != nil {
		return e
	}
	allowed := func() bool { return ctx.Err() == nil && g.sameFiles(s.grant()) }
	for i, path := range paths {
		if !allowed() || !filepath.IsAbs(path) {
			return errSharingUnavailable
		}
		var info os.FileInfo
		e = asUser(func() error { var err error; info, err = os.Stat(path); return err })
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			return errors.New("regular files required")
		}
		o.Files = append(o.Files, transfer.OfferFile{FileID: uint32(i + 1), Name: filepath.Base(path), Size: info.Size()})
	}
	if entries != nil && !matchingFiles(entries, o.Files) {
		return errors.New("clipboard files changed")
	}
	return s.sender.Send(ctx, o, func(_ context.Context, f transfer.OfferFile) (io.ReadCloser, error) {
		if !allowed() {
			return nil, errSharingUnavailable
		}
		var file *os.File
		err := asUser(func() error { var e error; file, e = os.Open(paths[f.FileID-1]); return e })
		return file, err
	})
}
func (s *sharingEpoch) CancelTransfer() {
	p := s.status()
	if p == nil || !p.Active {
		return
	}
	if p.Direction == "send" {
		if w := s.sending.Load(); w != nil && w.id == p.TransferID {
			w.cancel()
		}
		return
	}
	s.cancelReceive.Store(p.TransferID)
	s.wakeReceiver()
}
func (s *sharingEpoch) wakeReceiver() {
	select {
	case s.checkReceive <- struct{}{}:
	default:
	}
}

type desktopTransferStatus struct {
	Active           bool   `json:"active"`
	TransferID       uint64 `json:"transferId"`
	Direction        string `json:"direction"`
	State            string `json:"state"`
	FilesTotal       int    `json:"filesTotal"`
	FilesDone        int    `json:"filesDone"`
	BytesTotal       int64  `json:"bytesTotal"`
	BytesTransferred int64  `json:"bytesTransferred"`
	CurrentFile      string `json:"currentFile"`
	Error            string `json:"error,omitempty"`
}

func (s *sharingEpoch) status() *desktopTransferStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sender == nil {
		return nil
	}
	send := s.sender.Snapshot()
	if s.sendStatus.TransferID != 0 && (send.TransferID != s.sendStatus.TransferID || s.sendStatus.State == "failed") {
		if send.TransferID == s.sendStatus.TransferID {
			send.State = s.sendStatus.State
			send.Error = s.sendStatus.Error
		} else {
			send = s.sendStatus
		}
	}
	recv := s.receiver.Snapshot()
	p := send
	active := func(p transfer.Progress) bool {
		return p.TransferID != 0 && p.State != "complete" && p.State != "failed"
	}
	if active(recv) || (!active(send) && (recv.TransferID == s.latestID || send.TransferID == 0)) {
		p = recv
	}
	if p.TransferID == 0 {
		return nil
	}
	if p.Error != "" && p.Error != "传输已取消" {
		p.Error = "文件传输未完成"
	}
	return &desktopTransferStatus{active(p), p.TransferID, p.Direction, p.State, p.FilesTotal, p.FilesDone, p.BytesTotal, p.BytesTransferred, p.CurrentFile, p.Error}
}
