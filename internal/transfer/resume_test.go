package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type resumePipe struct {
	store *CheckpointStore
	s     *ResumableSender
	r     *ResumableReceiver
	out   *testLink
}

func newResumePipe(t *testing.T, dir string) *resumePipe {
	t.Helper()
	store, err := NewCheckpointStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &resumePipe{store: store, out: &testLink{}}
	p.s = NewResumableSender(p.out)
	p.r = NewResumableReceiver(&testLink{send: p.s.Handle}, store, func(ResumeQuery) error { return nil })
	p.out.send = p.r.Handle
	return p
}

// Each attempt ends the session and closes the store, including after a lost
// transport. Retries must recover solely from files left on disk.
func (p *resumePipe) send(t *testing.T, q ResumeQuery, data []byte) (ResumeResult, error) {
	t.Helper()
	defer func() {
		if err := errors.Join(p.r.Disconnect(), p.store.Close()); err != nil {
			t.Fatal(err)
		}
	}()
	return p.s.Send(timeout(t), q, bytes.NewReader(data))
}

func resumeFixture() (ResumeQuery, []byte) {
	data := make([]byte, 100_000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return ResumeQuery{TransferID: 91, FileID: 4, TotalSize: int64(len(data)), RelativePath: "bundle.tar.gz"}, data
}

func resumeDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func readResumeFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkResumeEntries(t *testing.T, dir string, count int) {
	t.Helper()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != count {
		t.Fatalf("expected %d entries, got %v, err=%v", count, entries, err)
	}
}

// Deliver a short final chunk for unaligned offsets. At 100% only the
// completion frame is lost, so the receiver must still await verification.
func dropResumeAt(t *testing.T, dir string, q ResumeQuery, data []byte, at int) string {
	t.Helper()
	p := newResumePipe(t, dir)
	left := at
	dropped := false
	p.out.send = func(b []byte) error {
		k, _, err := InspectV2(b)
		if err != nil {
			return err
		}
		if dropped || k == ResumeDoneFrame || (k == ResumeChunkFrame && left == 0) {
			dropped = true
			return io.ErrClosedPipe
		}
		if k == ResumeChunkFrame {
			n := min(left, len(b)-header-12)
			left -= n
			b = b[:header+12+n]
		}
		return p.r.Handle(b)
	}
	if _, err := p.send(t, q, data); !errors.Is(err, io.ErrClosedPipe) || left != 0 {
		t.Fatalf("drop at %d, %d bytes undelivered, err=%v", at, left, err)
	}
	part := checkResumeCheckpoint(t, dir, q, data, at)
	if !bytes.Equal(readResumeFile(t, part), data[:at]) {
		t.Fatalf("wrong partial at %d", at)
	}
	return part
}

func checkResumeCheckpoint(t *testing.T, dir string, q ResumeQuery, data []byte, at int) string {
	t.Helper()
	parts, err := filepath.Glob(filepath.Join(dir, "*.lrpart"))
	if err != nil || len(parts) != 1 {
		t.Fatalf("partials %v, err=%v", parts, err)
	}
	part := parts[0]
	var cp CheckpointRecord
	if err := json.Unmarshal(readResumeFile(t, part+".json"), &cp); err != nil {
		t.Fatal(err)
	}
	if cp.TransferID != q.TransferID || cp.FileID != q.FileID || cp.RelativePath != q.RelativePath ||
		cp.ReceivedBytes != int64(at) || cp.TotalSize != q.TotalSize || cp.UpdatedAt.IsZero() ||
		cp.PrefixSHA256 != resumeDigest(data[:at]) || cp.FinalSHA256 != resumeDigest(data) || cp.ConflictPolicy != q.ConflictPolicy {
		t.Fatalf("checkpoint at %d: %+v", at, cp)
	}
	return part
}

func checkResumeFrom(t *testing.T, dir string, q ResumeQuery, data []byte, offset int) {
	t.Helper()
	p := newResumePipe(t, dir)
	next := offset
	p.out.send = func(b []byte) error {
		k, _, err := InspectV2(b)
		if err != nil {
			return err
		}
		if k == ResumeChunkFrame {
			if got := binary.BigEndian.Uint64(b[header+4:]); got != uint64(next) {
				t.Fatalf("chunk starts at %d, want %d", got, next)
			}
			next += len(b) - header - 12
		}
		return p.r.Handle(b)
	}
	res, err := p.send(t, q, data)
	if err != nil || res.ResumeOffset != int64(offset) || next != len(data) || res.RelativePath != q.RelativePath || res.Skipped || res.Renamed {
		t.Fatalf("resume from %d, result=%+v, next=%d, err=%v", offset, res, next, err)
	}
	for _, v := range []Progress{p.s.Snapshot(), p.r.Snapshot()} {
		if v.State != "complete" || v.BytesTransferred != q.TotalSize || v.FilesDone != 1 {
			t.Fatalf("progress: %+v", v)
		}
	}
	checkResumeEntries(t, dir, 1)
	if got := readResumeFile(t, filepath.Join(dir, q.RelativePath)); sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatal("final SHA-256 mismatch")
	}
}

func TestResumeAfterDrop(t *testing.T) {
	q, data := resumeFixture()
	for _, at := range []int{0, 1, len(data) * 37 / 100, len(data) * 99 / 100, len(data)} {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			dir := t.TempDir()
			dropResumeAt(t, dir, q, data, at)
			checkResumeEntries(t, dir, 2)
			checkResumeFrom(t, dir, q, data, at)
		})
	}
	q.TotalSize = 0
	checkResumeFrom(t, t.TempDir(), q, nil, 0)
}

func TestResumePeriodicCheckpoint(t *testing.T) {
	dir := t.TempDir()
	q, block := resumeFixture()
	data := bytes.Repeat(block, 2*int(checkpointInterval)/len(block)+2)
	q.TotalSize = int64(len(data))
	p := newResumePipe(t, dir)
	received, last := 0, 0
	p.out.send = func(b []byte) error {
		if err := p.r.Handle(b); err != nil {
			return err
		}
		if k, _, _ := InspectV2(b); k == ResumeChunkFrame {
			received += len(b) - header - 12
			if received-last >= int(checkpointInterval) {
				checkResumeCheckpoint(t, dir, q, data, received)
				last = received
			}
		}
		return nil
	}
	if _, err := p.send(t, q, data); err != nil || last < 2*int(checkpointInterval) {
		t.Fatalf("last checkpoint %d, err=%v", last, err)
	}
	checkResumeEntries(t, dir, 1)
}

func TestStaleCheckpointRestartsAtZero(t *testing.T) {
	for _, mode := range []string{"corrupt", "truncated", "longer", "missing-part", "missing-json", "bad-json", "wrong-path", "wrong-hash", "changed-prefix", "changed-suffix"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			q, data := resumeFixture()
			const at = 37_000
			part := dropResumeAt(t, dir, q, data, at)
			sidecar := part + ".json"
			var err error
			switch mode {
			case "corrupt":
				b := readResumeFile(t, part)
				b[0] ^= 1
				err = os.WriteFile(part, b, 0600)
			case "truncated":
				err = os.Truncate(part, at-1)
			case "longer":
				err = os.Truncate(part, at+1)
			case "missing-part":
				err = os.Remove(part)
			case "missing-json":
				err = os.Remove(sidecar)
			case "bad-json":
				err = os.WriteFile(sidecar, []byte("{"), 0600)
			case "wrong-path", "wrong-hash":
				b := readResumeFile(t, sidecar)
				old, replacement := q.RelativePath, "../unrelated"
				if mode == "wrong-hash" {
					old, replacement = resumeDigest(data[:at]), resumeDigest(nil)
				}
				err = os.WriteFile(sidecar, bytes.ReplaceAll(b, []byte(old), []byte(replacement)), 0600)
			case "changed-prefix":
				data[0] ^= 1
			case "changed-suffix":
				data[len(data)-1] ^= 1
				q.FinalSHA256 = resumeDigest(data)
			}
			if err != nil {
				t.Fatal(err)
			}
			checkResumeFrom(t, dir, q, data, 0)
		})
	}
}

func TestResumePauseAndCancel(t *testing.T) {
	q, data := resumeFixture()
	for _, mode := range []string{"sender-pause", "receiver-pause", "sender-cancel", "receiver-cancel"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			p := newResumePipe(t, dir)
			stoppedAt := 0
			p.out.send = func(b []byte) error {
				if err := p.r.Handle(b); err != nil {
					return err
				}
				k, _, _ := InspectV2(b)
				if k == ResumeChunkFrame && stoppedAt == 0 {
					stoppedAt = len(b) - header - 12
					switch mode {
					case "sender-pause":
						p.s.Pause()
					case "receiver-pause":
						return p.r.Pause()
					case "sender-cancel":
						p.s.Cancel()
					case "receiver-cancel":
						return p.r.Cancel()
					}
				}
				return nil
			}
			if _, err := p.send(t, q, data); err == nil || errors.Is(err, context.DeadlineExceeded) || stoppedAt == 0 {
				t.Fatalf("unexpected stop at %d: %v", stoppedAt, err)
			}
			if mode == "sender-pause" || mode == "receiver-pause" {
				if p.s.Snapshot().State != "paused" || p.r.Snapshot().State != "paused" {
					t.Fatal("pause state not synchronized")
				}
				checkResumeEntries(t, dir, 2)
				checkResumeFrom(t, dir, q, data, stoppedAt)
			} else {
				if p.s.Snapshot().State != "cancelled" || p.r.Snapshot().State != "cancelled" {
					t.Fatal("cancellation state not synchronized")
				}
				checkResumeEntries(t, dir, 0)
			}
		})
	}
}

func TestResumeDestinationConflicts(t *testing.T) {
	for _, policy := range []ConflictPolicy{ConflictOverwrite, ConflictRename, ConflictSkip} {
		t.Run(policy.String(), func(t *testing.T) {
			dir := t.TempDir()
			q, data := resumeFixture()
			q.ConflictPolicy = policy
			dst := filepath.Join(dir, q.RelativePath)
			if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			if policy == ConflictOverwrite {
				dropResumeAt(t, dir, q, data, len(data))
				if string(readResumeFile(t, dst)) != "original" {
					t.Fatal("overwrote the destination before final verification")
				}
				checkResumeFrom(t, dir, q, data, len(data))
				return
			}
			res, err := newResumePipe(t, dir).send(t, q, data)
			if err != nil || res.Skipped != (policy == ConflictSkip) || res.Renamed != (policy == ConflictRename) {
				t.Fatal(res, err)
			}
			if string(readResumeFile(t, dst)) != "original" {
				t.Fatal("original file changed")
			}
			if policy == ConflictSkip {
				checkResumeEntries(t, dir, 1)
			} else {
				checkResumeEntries(t, dir, 2)
				if res.RelativePath != "bundle.tar (1).gz" || !bytes.Equal(readResumeFile(t, filepath.Join(dir, res.RelativePath)), data) {
					t.Fatal("wrong renamed file", res)
				}
			}
		})
	}
}
