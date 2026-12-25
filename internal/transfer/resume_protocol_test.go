package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResumeProofMismatchRestarts(t *testing.T) {
	dir := t.TempDir()
	q, data := resumeFixture()
	dropResumeAt(t, dir, q, data, 37000)
	p := newResumePipe(t, dir)
	changed := false
	p.out.send = func(b []byte) error {
		k, id, err := InspectV2(b)
		if err != nil {
			return err
		}
		if _, _, err := Inspect(b); err == nil {
			t.Fatal("Slice 3 accepted a v2 frame")
		}
		if k == ResumeProofFrame {
			var proof ResumeProof
			if decodeV2(b, &proof) != nil || proof.ReceivedBytes != 37000 || proof.PrefixSHA256 != resumeDigest(data[:37000]) {
				t.Fatal(proof)
			}
			proof.PrefixSHA256 = resumeDigest(nil)
			b, err = encodeV2(k, id, proof)
			if err != nil {
				return err
			}
			changed = true
		}
		return p.r.Handle(b)
	}
	res, err := p.send(t, q, data)
	if err != nil || !changed || res.ResumeOffset != 0 || !bytes.Equal(data, readResumeFile(t, filepath.Join(dir, q.RelativePath))) {
		t.Fatal(res, err)
	}
}

func TestResumeRejectsBadDataBeforeOverwrite(t *testing.T) {
	for _, mode := range []string{"offset", "file-id", "extra-byte", "chunk", "final-hash", "on-disk", "early-done", "before-proof"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			q, data := resumeFixture()
			q.ConflictPolicy = ConflictOverwrite
			dst := filepath.Join(dir, q.RelativePath)
			if err := os.WriteFile(dst, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			p := newResumePipe(t, dir)
			injected := false
			p.out.send = func(b []byte) error {
				k, id, err := InspectV2(b)
				if err != nil {
					return err
				}
				if !injected && k == ResumeChunkFrame {
					c := decodeResumeChunk(b)
					switch mode {
					case "offset":
						c.Offset++
					case "file-id":
						c.FileID++
					case "extra-byte":
						if c.Offset+int64(len(c.Data)) != q.TotalSize {
							return p.r.Handle(b)
						}
						c.Data = append(c.Data, 0)
					case "chunk":
						c.Data[0] ^= 1
					case "early-done":
						injected = true
						done, err := encodeV2(ResumeDoneFrame, id, FileDone{id, q.FileID, q.TotalSize, resumeDigest(data)})
						if err != nil {
							return err
						}
						return p.r.Handle(done)
					default:
						return p.r.Handle(b)
					}
					b, injected = c.encode(id), true
				}
				if k == ResumeProofFrame && mode == "before-proof" {
					b = (ResumeChunk{q.FileID, 0, data[:1]}).encode(id)
					injected = true
				}
				if k == ResumeDoneFrame && mode == "final-hash" {
					b = bytes.ReplaceAll(b, []byte(resumeDigest(data)), []byte(strings.Repeat("0", 64)))
					injected = true
				}
				if k == ResumeDoneFrame && mode == "on-disk" {
					// Mutate through the owned handle. Windows denies other writers.
					if _, err := p.r.current.file.WriteAt([]byte{data[0] ^ 1}, 0); err != nil {
						t.Fatal(err)
					}
					injected = true
				}
				return p.r.Handle(b)
			}
			if _, err := p.send(t, q, data); !injected || err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("invalid transfer not rejected promptly", err)
			}
			if string(readResumeFile(t, dst)) != "keep" {
				t.Fatal("published unverified bytes")
			}
		})
	}
}

func TestResumeRequiresNewApproval(t *testing.T) {
	dir := t.TempDir()
	q, data := resumeFixture()
	dropResumeAt(t, dir, q, data, 1)
	for _, approve := range []func(ResumeQuery) error{nil, func(ResumeQuery) error { return ErrPermissionDenied }} {
		p := newResumePipe(t, dir)
		p.r.approve = approve
		if _, err := p.send(t, q, data); err == nil {
			t.Fatal("resumed without approval")
		}
	}
	checkResumeFrom(t, dir, q, data, 1)
}

func TestDiscardPausedAndRejectCompetingWriter(t *testing.T) {
	dir := t.TempDir()
	q, data := resumeFixture()
	dropResumeAt(t, dir, q, data, 37000)
	s, err := NewCheckpointStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := NewResumableReceiver(&testLink{send: func([]byte) error { return nil }}, s, func(ResumeQuery) error { return nil })
	defer r.Disconnect()
	q.FinalSHA256 = resumeDigest(data)
	b, err := encodeV2(ResumeQueryFrame, q.TransferID, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Handle(b); err != nil {
		t.Fatal(err)
	}
	if s.Discard(q) == nil {
		t.Fatal("removed an active checkpoint")
	}
	if err := r.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := s.Discard(q); err != nil {
		t.Fatal(err)
	}
	checkResumeEntries(t, dir, 0)
}

func TestResumeLostAcknowledgement(t *testing.T) {
	dir := t.TempDir()
	q, data := resumeFixture()
	p := newResumePipe(t, dir)
	p.r.t = &testLink{send: func(b []byte) error {
		switch FrameType(b[1]) {
		case ResumeResultFrame:
			return io.ErrClosedPipe
		case ResumeRejectFrame:
			t.Fatal("rejected an already committed file")
		}
		return p.s.Handle(b)
	}}
	if _, err := p.send(t, q, data); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if p.r.Snapshot().State != "complete" || !bytes.Equal(data, readResumeFile(t, filepath.Join(dir, q.RelativePath))) {
		t.Fatal("lost committed state")
	}
	checkResumeEntries(t, dir, 1)
}

func TestResumeNestedPathAndLateConflict(t *testing.T) {
	for _, policy := range []ConflictPolicy{ConflictRename, ConflictSkip} {
		t.Run(policy.String(), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(dir, "sub", "file")
			q, data := resumeFixture()
			q.RelativePath, q.ConflictPolicy = "sub\\.\\file", policy
			p := newResumePipe(t, dir)
			p.out.send = func(b []byte) error {
				if FrameType(b[1]) == ResumeDoneFrame {
					if err := os.WriteFile(dst, []byte("late"), 0600); err != nil {
						return err
					}
				}
				return p.r.Handle(b)
			}
			res, err := p.send(t, q, data)
			if err != nil || string(readResumeFile(t, dst)) != "late" {
				t.Fatal(res, err)
			}
			if policy == ConflictRename && (!res.Renamed || res.RelativePath != "sub/file (1)" ||
				!bytes.Equal(data, readResumeFile(t, filepath.Join(dir, res.RelativePath)))) {
				t.Fatal(res)
			}
			if policy == ConflictSkip && (!res.Skipped || res.RelativePath != "sub/file") {
				t.Fatal(res)
			}
		})
	}
}

func TestV2FrameBoundaries(t *testing.T) {
	for _, b := range [][]byte{
		nil, chunk(1, 2, 0, []byte{3}), frame(OfferPage, 1, 10),
		(ResumeChunk{1, 0, nil}).encode(1),
		(ResumeChunk{1, 0, []byte("x")}).encode(0),
		(ResumeChunk{1, 0, make([]byte, ChunkPayloadSize+1)}).encode(1),
		(ResumeChunk{1, 0, make([]byte, MaxWireMessageBytes)}).encode(1),
	} {
		if _, _, err := InspectV2(b); err == nil {
			t.Fatalf("accepted malformed frame of size %d", len(b))
		}
	}
	for _, k := range []FrameType{0, 31, 34, ResumePauseFrame, ResumeCancelFrame, ResumeRejectFrame} {
		if _, err := encodeV2(k, 1, struct{}{}); err == nil {
			t.Fatal(k)
		}
	}
}

func TestResumeHardLinkCannotWriteThrough(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	q, data := resumeFixture()
	part := dropResumeAt(t, dir, q, data, 100)
	link := filepath.Join(outside, "keep")
	if err := os.Link(part, link); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	checkResumeFrom(t, dir, q, data, 0)
	if !bytes.Equal(readResumeFile(t, link), data[:100]) {
		t.Fatal("wrote through hard-linked partial")
	}
}

func TestResumeBackpressureAndContextLoss(t *testing.T) {
	dir := t.TempDir()
	q, data := resumeFixture()
	p := newResumePipe(t, dir)
	waiting := make(chan struct{})
	p.out.send = func(b []byte) error {
		if err := p.r.Handle(b); err != nil {
			return err
		}
		if FrameType(b[1]) == ResumeChunkFrame {
			p.out.amount.Store(DefaultHighWaterBytes)
			close(waiting)
		}
		return nil
	}
	ctx, cancel := context.WithCancel(timeout(t))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.s.Send(ctx, q, bytes.NewReader(data))
		done <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := p.s.Send(ctx, q, bytes.NewReader(data)); err == nil {
		t.Fatal("second sender acquired an active stream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-timeout(t).Done():
		t.Fatal("backpressure blocked context cancellation")
	}
	if err := errors.Join(p.r.Disconnect(), p.store.Close()); err != nil {
		t.Fatal(err)
	}
	checkResumeFrom(t, dir, q, data, ChunkPayloadSize)
}
