package clipboardwire

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestFileLifetimeMonotonic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l FileLifetime
		defer l.Revoke()
		for _, ttl := range []time.Duration{0, -1, MaxFileOfferTTL + 1} {
			if _, err := l.Replace(t.Context(), testRef, ttl); err == nil {
				t.Fatal("accepted invalid TTL", ttl)
			}
		}
		first, err := l.Replace(t.Context(), testRef, MaxFileOfferTTL)
		if err != nil {
			t.Fatal(err)
		}
		old, other := testRef, testRef
		old.UpdateID--
		other.Origin[0]++
		for _, id := range []Ref{testRef, old, other} {
			if _, err := l.Replace(t.Context(), id, time.Minute); !errors.Is(err, ErrFileStale) || first.Err() != nil {
				t.Fatal("stale offer changed the live lease", err)
			}
		}
		next := testRef
		next.Generation++
		next.UpdateID = 1
		second, err := l.Replace(t.Context(), next, time.Second)
		if err != nil || first.Err() != context.Canceled || second.Err() != nil {
			t.Fatal("generation change", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if second.Err() != context.DeadlineExceeded {
			t.Fatal("lease survived expiry")
		}
		for _, id := range []Ref{testRef, next} {
			if _, err := l.Replace(t.Context(), id, time.Minute); !errors.Is(err, ErrFileStale) {
				t.Fatal("replay renewed expired lease", err)
			}
		}
	})
}

func TestFileServerCreditsAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s FileServer
		defer s.Revoke()
		o := FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{{Name: "f", Size: MaxChunkPayload + 1}}}
		if err := s.Offer(t.Context(), o, time.Minute, func(_ context.Context, _ FileContentPullReq, dst []byte) (int, error) {
			return len(dst), io.EOF
		}); err != nil {
			t.Fatal(err)
		}
		o.Entries[0].Size = 0 // Later mutations must not change the snapshot.
		blocked := make(chan struct{}, MaxFileRequests+1)
		send := func(ctx context.Context, frame FileFrame) error {
			if _, ok := frame.(FileContentPullChunk); ok {
				blocked <- struct{}{}
				<-ctx.Done() // No transport credit.
			}
			return ctx.Err()
		}
		r := FileContentPullReq{OfferID: testRef, Length: MaxChunkPayload + 1, RequestID: 1}
		var results []<-chan error
		start := func() {
			t.Helper()
			done, err := s.Start(r, send)
			if err != nil {
				t.Fatal(err)
			}
			results = append(results, done)
		}
		for range MaxFileRequests {
			start()
			if _, err := s.Start(r, send); !errors.Is(err, ErrFileBusy) {
				t.Fatal("duplicate request", err)
			}
			r.RequestID++
		}
		synctest.Wait()
		if _, err := s.Start(r, send); !errors.Is(err, ErrFileBusy) || len(blocked) != MaxFileRequests {
			t.Fatal("in-flight limit", err)
		}
		cancel := FileContentPullCancel{r, CodeStale}
		cancel.RequestID = 1
		cancel.Offset++
		if s.Cancel(cancel) {
			t.Fatal("misrouted cancellation")
		}
		cancel.Offset--
		if !s.Cancel(cancel) || <-results[0] != context.Canceled || s.Cancel(cancel) {
			t.Fatal("lost or retained canceled request")
		}
		start() // Returned credit can be used immediately.
		s.Revoke()
		for _, done := range results[1:] {
			if err := <-done; err != context.Canceled {
				t.Fatal("revocation failed", err)
			}
		}
		if _, err := s.Start(r, send); !errors.Is(err, ErrFileStale) {
			t.Fatal("served after revocation", err)
		}
	})
}

func TestFileServerReadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s FileServer
		defer s.Revoke()
		o := FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{{Name: "f", Size: 2}}}
		if err := s.Offer(t.Context(), o, time.Minute, func(ctx context.Context, r FileContentPullReq, dst []byte) (int, error) {
			if r.RequestID == 1 {
				return len(dst) - 1, io.EOF
			}
			<-ctx.Done()
			return 0, ctx.Err()
		}); err != nil {
			t.Fatal(err)
		}
		var sent []FileFrame
		send := func(_ context.Context, f FileFrame) error { sent = append(sent, f); return nil }
		r := FileContentPullReq{OfferID: testRef, Length: 3, RequestID: 1}
		if _, err := s.Start(r, send); err == nil {
			t.Fatal("accepted a range past EOF")
		}
		r.Length = 2
		for _, tc := range []struct {
			want error
			code Code
		}{
			{io.ErrUnexpectedEOF, CodeInvalid}, {context.DeadlineExceeded, CodeTimeout},
		} {
			done, err := s.Start(r, send)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != tc.want || len(sent) != 1 || sent[0] != (FileContentPullCancel{r, tc.code}) {
				t.Fatal("failed read must send only a cancel", err, sent)
			}
			sent = nil
			r.RequestID++
		}
	})
}

func TestFileServerReplacementAfterLastChunk(t *testing.T) {
	var s FileServer
	o := FileOffer{OfferID: testRef, Entries: []FileDescriptorEntry{{Name: "one", Size: 1}}}
	if err := s.Offer(t.Context(), o, time.Minute, func(context.Context, FileContentPullReq, []byte) (int, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
	var frames []FileFrame
	done, err := s.Start(FileContentPullReq{OfferID: testRef, Length: 1, RequestID: 1}, func(_ context.Context, m FileFrame) error {
		frames = append(frames, m)
		if _, ok := m.(FileContentPullChunk); ok {
			s.Revoke()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || len(frames) != 2 {
		t.Fatal("late cancel after successful range", err, len(frames))
	}
}

func TestFileErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code Code
	}{
		{ErrFileStale, CodeStale}, {ErrClipboardDenied, CodeDenied}, {ErrFileBusy, CodeBusy},
		{context.DeadlineExceeded, CodeTimeout}, {invalid, CodeInvalid},
		{io.ErrClosedPipe, CodeUnsupported}, {errors.New("disk error"), CodeUnsupported},
	} {
		if got := FileErrorCode(tc.err); got != tc.code {
			t.Fatalf("got %d want %d", got, tc.code)
		}
	}
}
