package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func downloadPipe(t *testing.T, ctx context.Context, destination string) *resumePipe {
	t.Helper()
	store, err := NewDownloadCheckpointStore(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	p := &resumePipe{store: store, out: &testLink{}}
	p.s = NewResumableSender(p.out)
	replies := &testLink{send: func(b []byte) error {
		if bytes.Contains(b, []byte("private")) {
			t.Fatal("disclosed local destination in reply")
		}
		return p.s.Handle(b)
	}}
	p.r = NewResumableReceiver(replies, store, func(ResumeQuery) error { return nil })
	p.out.send = p.r.Handle
	return p
}

func TestDownloadPrivateDestination(t *testing.T) {
	for _, policy := range []ConflictPolicy{ConflictRename, ConflictSkip, ConflictOverwrite} {
		t.Run(policy.String(), func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "private.bin")
			if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			q, data := resumeFixture()
			q.ConflictPolicy = policy
			p := downloadPipe(t, t.Context(), dst)
			wire, err := p.send(t, q, data)
			if err != nil || wire != (ResumeResult{FileID: q.FileID, RelativePath: q.RelativePath, Skipped: policy == ConflictSkip}) {
				t.Fatalf("wire result %+v, err %v", wire, err)
			}
			want := ResumeResult{FileID: q.FileID, RelativePath: "private.bin", Skipped: policy == ConflictSkip}
			entries := 1
			if policy == ConflictRename {
				want.RelativePath, want.Renamed, entries = "private (1).bin", true, 2
			}
			if got := p.r.Result(); got != want {
				t.Fatalf("local result %+v, want %+v", got, want)
			}
			if policy != ConflictOverwrite && string(readResumeFile(t, dst)) != "original" {
				t.Fatal("changed existing file")
			}
			if !want.Skipped && !bytes.Equal(readResumeFile(t, filepath.Join(dir, want.RelativePath)), data) {
				t.Fatal("wrong content at private destination")
			}
			checkResumeEntries(t, dir, entries)
		})
	}
}

func TestDownloadReopenCheckpoint(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "private.bin")
	if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	q, data := resumeFixture()
	q.ConflictPolicy = ConflictOverwrite
	p := downloadPipe(t, t.Context(), dst)
	dropped := false
	p.out.send = func(b []byte) error {
		if dropped {
			return io.ErrClosedPipe
		}
		if FrameType(b[1]) == ResumeChunkFrame {
			dropped = true
		}
		return p.r.Handle(b)
	}
	if _, err := p.send(t, q, data); !errors.Is(err, io.ErrClosedPipe) || p.r.Result() != (ResumeResult{}) {
		t.Fatalf("disconnect: %+v, err %v", p.r.Result(), err)
	}
	parts, err := filepath.Glob(filepath.Join(dir, "*.part"))
	if err != nil || len(parts) != 1 || !bytes.Equal(readResumeFile(t, parts[0]), data[:ChunkPayloadSize]) {
		t.Fatalf("unexpected staging files %v, err %v", parts, err)
	}
	var cp CheckpointRecord
	if err := json.Unmarshal(readResumeFile(t, parts[0]+".json"), &cp); err != nil || cp.RelativePath != q.RelativePath ||
		cp.ReceivedBytes != ChunkPayloadSize || cp.PrefixSHA256 != resumeDigest(data[:ChunkPayloadSize]) || cp.FinalSHA256 != resumeDigest(data) {
		t.Fatalf("checkpoint %+v, err %v", cp, err)
	}

	// Only the on-disk prefix survives. The next process must verify and
	// accept it before writing any new bytes or replacing the destination.
	p = downloadPipe(t, t.Context(), dst)
	next := int64(ChunkPayloadSize)
	p.out.send = func(b []byte) error {
		if string(readResumeFile(t, dst)) != "original" {
			t.Fatal("replaced destination before final verification")
		}
		if FrameType(b[1]) == ResumeChunkFrame {
			c := decodeResumeChunk(b)
			if c.Offset != next {
				t.Fatalf("chunk at %d, expected %d", c.Offset, next)
			}
			next += int64(len(c.Data))
		}
		return p.r.Handle(b)
	}
	wire, err := p.send(t, q, data)
	if err != nil || next != q.TotalSize || wire.ResumeOffset != ChunkPayloadSize || p.r.Result().ResumeOffset != ChunkPayloadSize {
		t.Fatalf("resume %+v, next %d, err %v", wire, next, err)
	}
	if !bytes.Equal(readResumeFile(t, dst), data) {
		t.Fatal("wrong resumed contents")
	}
	checkResumeEntries(t, dir, 1)
}

func TestDownloadCancellation(t *testing.T) {
	for _, mode := range []string{"explicit", "context", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "private.bin")
			if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			q, data := resumeFixture()
			q.ConflictPolicy = ConflictOverwrite
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := downloadPipe(t, ctx, dst)
			p.out.send = func(b []byte) error {
				switch FrameType(b[1]) {
				case ResumeChunkFrame:
					if mode == "corrupt" {
						b[len(b)-1] ^= 1
					}
					if err := p.r.Handle(b); err != nil {
						return err
					}
					if mode == "explicit" {
						return p.r.Cancel()
					}
					return nil
				case ResumeDoneFrame:
					if mode == "context" {
						cancel()
					}
				}
				return p.r.Handle(b)
			}
			_, err := p.send(t, q, data)
			if err == nil || mode != "corrupt" && !errors.Is(err, context.Canceled) || p.r.Result() != (ResumeResult{}) {
				t.Fatalf("unexpected result %+v, err %v", p.r.Result(), err)
			}
			if string(readResumeFile(t, dst)) != "original" {
				t.Fatal("published cancelled or corrupt download")
			}
			if mode == "context" {
				// Session loss preserves a checkpoint even at 100%.
				checkResumeEntries(t, dir, 3)
			} else {
				checkResumeEntries(t, dir, 1)
			}
		})
	}
}

func TestDownloadRejectsInvalidPaths(t *testing.T) {
	dir := t.TempDir()
	for _, dst := range []string{"relative.bin", filepath.Join(dir, ".landremote-secret"), filepath.Join(dir, "NUL")} {
		if store, err := NewDownloadCheckpointStore(t.Context(), dst); err == nil {
			store.Close()
			t.Errorf("accepted local destination %q", dst)
		}
	}
	store, err := NewDownloadCheckpointStore(t.Context(), filepath.Join(dir, "private.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	replies := &testLink{send: func(b []byte) error {
		if k, _, err := InspectV2(b); err != nil || k != ResumeRejectFrame {
			t.Fatalf("expected empty rejection, got %x", b)
		}
		return nil
	}}
	r := NewResumableReceiver(replies, store, func(ResumeQuery) error { return nil })
	defer r.Disconnect()
	q, _ := resumeFixture()
	for _, remote := range []string{"", "../escape", "/absolute", "C:/host.bin", "sub/file", "sub\\file", ".landremote-sidecar", "NUL"} {
		q.RelativePath = remote
		b, err := encodeV2(ResumeQueryFrame, q.TransferID, q)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Handle(b); err == nil {
			t.Fatalf("accepted remote path %q", remote)
		}
	}
	checkResumeEntries(t, dir, 0)
}
