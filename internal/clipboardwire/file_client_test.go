package clipboardwire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"testing/synctest"
)

func TestFileClientRejectsCorruptStreams(t *testing.T) {
	r := sampleFilePullReq()
	data := make([]byte, r.Length)
	resp := FileContentPullResp{r, sha256.Sum256(data)}
	first := FileContentPullChunk{r, 0, data[:MaxChunkPayload]}
	last := FileContentPullChunk{r, MaxChunkPayload, []byte{1}} // wrong digest
	for name, frames := range map[string][]FileFrame{
		"chunk before response": {first},
		"duplicate response":    {resp, resp},
		"duplicate chunk":       {resp, first, first},
		"gap":                   {resp, last},
		"short":                 {resp, FileContentPullChunk{r, 0, []byte{1}}},
		"digest":                {resp, first, last},
	} {
		t.Run(name, func(t *testing.T) {
			var c FileClient
			var sent []FileFrame
			c.Send = func(_ context.Context, m FileFrame) error {
				sent = append(sent, m)
				if m == r {
					for i, f := range frames {
						err := c.Push(f)
						if i < len(frames)-1 && err != nil || i == len(frames)-1 && err != invalid {
							t.Fatal("unexpected result", i, err)
						}
					}
					if err := c.Push(resp); err != ErrFileStale {
						t.Fatal("terminal failure reopened", err)
					}
				}
				return nil
			}
			got, err := c.Pull(t.Context(), r)
			if got != nil || err != invalid || len(sent) != 2 || sent[1] != (FileContentPullCancel{r, CodeInvalid}) {
				t.Fatal("published unverified bytes or failed to cancel", err, sent)
			}
		})
	}
}

func TestFileClientResponseBinding(t *testing.T) {
	r := sampleFilePullReq()
	want := bytes.Repeat([]byte{42}, int(r.Length))
	var c FileClient
	c.Send = func(_ context.Context, m FileFrame) error {
		if m != r {
			t.Fatal("unexpected send", m)
		}
		for _, change := range []func(*FileContentPullReq){
			func(r *FileContentPullReq) { r.RequestID++ },
			func(r *FileContentPullReq) { r.OfferID.Generation++ },
			func(r *FileContentPullReq) { r.OfferID.UpdateID++ },
			func(r *FileContentPullReq) { r.OfferID.Origin[1]++ },
			func(r *FileContentPullReq) { r.Offset++ },
			func(r *FileContentPullReq) { r.Length++ },
			func(r *FileContentPullReq) { r.FileIndex++ },
		} {
			other := r
			change(&other)
			if err := c.Push(FileContentPullResp{FileContentPullReq: other}); err != ErrFileStale {
				t.Fatal("unrelated response reached request", other, err)
			}
			if err := c.Push(FileContentPullCancel{other, CodeStale}); err != ErrFileStale {
				t.Fatal("unrelated cancel reached request", other, err)
			}
		}
		buf := bytes.Clone(want)
		for _, f := range []FileFrame{
			FileContentPullResp{r, sha256.Sum256(want)},
			FileContentPullChunk{r, 0, buf[:MaxChunkPayload]},
			FileContentPullChunk{r, MaxChunkPayload, buf[MaxChunkPayload:]},
		} {
			if err := c.Push(f); err != nil {
				t.Fatal(err)
			}
			if chunk, ok := f.(FileContentPullChunk); ok {
				clear(chunk.Data)
			}
		}
		return nil
	}
	got, err := c.Pull(t.Context(), r)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("borrowed transport data escaped", err)
	}
	if err := c.Push(FileContentPullCancel{r, CodeBusy}); err != ErrFileStale {
		t.Fatal("late cancel", err)
	}
}

func TestFileClientPeerCancellation(t *testing.T) {
	r := sampleFilePullReq()
	for code, want := range map[Code]error{
		CodeBusy: ErrFileBusy, CodeStale: ErrFileStale, CodeTimeout: context.DeadlineExceeded, CodeDenied: context.Canceled,
	} {
		var c FileClient
		c.Send = func(_ context.Context, m FileFrame) error {
			if m != r {
				t.Fatal("echoed peer cancellation", m)
			}
			if err := c.Push(FileContentPullCancel{r, code}); err != FileCancelError(code) {
				t.Fatal(err)
			}
			return nil
		}
		got, err := c.Pull(t.Context(), r)
		if got != nil || err != FileCancelError(code) || !errors.Is(err, want) {
			t.Fatal(code, err)
		}
	}
}

func TestFileClientCancelDuringSend(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := sampleFilePullReq()
	cancelled := false
	c := FileClient{Send: func(call context.Context, frame FileFrame) error {
		if frame == req {
			cancel() // The request entered the queue just before shutdown.
			return call.Err()
		}
		cancelled = frame == (FileContentPullCancel{req, CodeStale}) && call.Err() == nil
		return nil
	}}
	if _, err := c.Pull(ctx, req); err != context.Canceled || !cancelled {
		t.Fatal("queued request survived cancellation", err)
	}
}

func TestFileClientQuotaAndLocalCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sent := make(chan FileFrame, MaxFileRequests+2)
		c := FileClient{Send: func(ctx context.Context, m FileFrame) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			sent <- m
			return nil
		}}
		done := make(chan error, MaxFileRequests)
		pending := make(map[FileContentPullReq]bool)
		r := sampleFilePullReq()
		for range MaxFileRequests {
			go func(req FileContentPullReq) {
				_, err := c.Pull(ctx, req)
				done <- err
			}(r)
			if <-sent != r {
				t.Fatal("wrong request")
			}
			pending[r] = true
			if _, err := c.Pull(ctx, r); err != ErrFileBusy {
				t.Fatal("duplicate request", err)
			}
			r.RequestID++
		}
		if _, err := c.Pull(ctx, r); err != ErrFileBusy || len(sent) != 0 {
			t.Fatal("quota exceeded", err)
		}
		cancel()
		synctest.Wait()
		if len(done) != MaxFileRequests || len(sent) != MaxFileRequests {
			t.Fatal("pending requests did not cancel immediately", len(done), len(sent))
		}
		for range MaxFileRequests {
			if err := <-done; err != context.Canceled {
				t.Fatal(err)
			}
			m, ok := (<-sent).(FileContentPullCancel)
			if !ok || m.Code != CodeStale || !pending[m.Request()] {
				t.Fatal("missing or duplicate cancellation", m)
			}
			delete(pending, m.Request())
		}
		// Credit is available again. This time let the peer stall until timeout.
		if _, err := c.Pull(t.Context(), r); err != context.DeadlineExceeded || len(sent) != 2 || <-sent != r || <-sent != (FileContentPullCancel{r, CodeTimeout}) {
			t.Fatal("stalled request did not time out and cancel", err)
		}
	})
}
