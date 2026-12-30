package windrop

import (
	"context"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
	"landremote/internal/dropwire"
)

func TestRangeProgressIsNotCoverage(t *testing.T) {
	o := dragging(t)
	p := clipboardwire.FileContentPullReq{OfferID: o.req.Offer.OfferID, RequestID: 1, Length: 6}
	if _, err := o.Pull(t.Context(), p); err != ErrDenied {
		t.Fatal("premature pull", err)
	}
	authorize(t, o)
	o.open(0)
	expiry := time.Now().Add(time.Second)
	o.deadline = expiry
	if _, err := o.Pull(t.Context(), p); err != nil || !o.deadline.After(expiry) || o.BytesProvided != 0 || o.FilesCovered != 0 {
		t.Fatal("refill must refresh timeout without counting delivery", err)
	}
	p.OfferID.Generation++
	if _, err := o.Pull(t.Context(), p); err != ErrDenied {
		t.Fatal("wrong ref", err)
	}
	p.OfferID.Generation--
	o.req.Source = testSource(func(context.Context, clipboardwire.FileContentPullReq) ([]byte, error) {
		o.stop(dropwire.ReasonStaleGrant, ErrDenied)
		return []byte("sample"), nil
	})
	if b, err := o.Pull(t.Context(), p); err != ErrDenied || b != nil {
		t.Fatal("late pull escaped revocation")
	}
}

func TestExtractionCoverage(t *testing.T) {
	o := dragging(t)
	authorize(t, o)
	o.open(0)
	o.open(0) // clone
	o.read(0, 3, 3)
	o.read(0, 3, 3)
	o.returned(dragDrop, 1)
	if o.result.BytesProvided != 6 || o.result.DeliveredFiles != 0 || o.result.State != dropwire.StateExtracting {
		t.Fatal("duplicate bytes counted as coverage", o.result)
	}
	o.read(0, 0, 1)
	o.read(0, 1, 2)
	o.release(0)
	if o.phase == retired || o.result.DeliveredFiles != 1 {
		t.Fatal("did not wait for last release")
	}
	o.release(0)
	if o.result.State != dropwire.StateCompleted || o.result.BytesProvided != 9 || o.result.Validate() != nil {
		t.Fatal(o.result)
	}
	if o.canAccess(false) {
		t.Fatal("completed lease continued serving")
	}
}

func TestBoundedCoverage(t *testing.T) {
	c := coverage{size: 4096}
	for i := 0; i < maxIntervals; i++ {
		c.add(uint64(i*2), 1)
	}
	if len(c.ranges) != maxIntervals || c.unknown {
		t.Fatal("unexpected budget")
	}
	c.add(0, 1)
	if c.unknown {
		t.Fatal("repeat spent an interval")
	}
	c.add(4095, 1)
	if !c.unknown || len(c.ranges) != 0 || c.add(0, 4096) {
		t.Fatal("fragmentation overclaim")
	}
	empty := coverage{}
	if !empty.add(0, 0) || empty.add(0, 0) {
		t.Fatal("empty coverage requires exactly one successful stream")
	}
	c = coverage{size: 5}
	if c.add(^uint64(0), 6) || c.add(0, 6) || c.add(1, 0) || len(c.ranges) != 0 {
		t.Fatal("accepted invalid ranges")
	}
}

func TestAsyncExtraction(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hr, effect, n uint32
		state         uint8
	}{
		{"complete", 0, 1, 6, dropwire.StateCompleted},
		{"partial", 0, 1, 5, dropwire.StateUnknown},
		{"failed", 0x80004005, 1, 6, dropwire.StateFailedAfterAccept},
		{"none", 0, 0, 6, dropwire.StateFailedAfterAccept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := dragging(t)
			authorize(t, o)
			if !o.asyncStart() || o.asyncStart() {
				t.Fatal("bad StartOperation count")
			}
			o.open(0)
			o.returned(dragDrop, 1)
			o.read(0, 0, tc.n)
			o.release(0)
			if o.phase == retired {
				t.Fatal("retired before EndOperation")
			}
			o.asyncEnd(tc.hr, tc.effect)
			o.asyncEnd(0, 1)
			if o.result.State != tc.state || o.EndHRESULT != tc.hr || o.EndEffect != tc.effect || o.result.Validate() != nil {
				t.Fatalf("incorrect async result %+v %+v", o.result, o.ExtractionState)
			}
		})
	}
	o := dragging(t)
	authorize(t, o)
	o.failedRead(0x8003001e)
	o.returned(dragDrop, 1)
	if o.result.State != dropwire.StateFailedAfterAccept {
		t.Fatal(o.result)
	}
}

func TestExtractionDeadlines(t *testing.T) {
	for _, seconds := range []int{30, 90, 300} {
		o := dragging(t)
		authorize(t, o)
		o.open(0)
		now := time.Now()
		for i := 1; i <= seconds/30; i++ {
			// Simulate a still-synchronous Drop reading at 30 second intervals.
			o.observeRead(0, 0, 6, now.Add(time.Duration(i*30)*time.Second))
			if o.phase == retired {
				t.Fatal("gesture timeout interrupted extraction", seconds)
			}
		}
		o.release(0)
		o.returned(dragDrop, 1)
		if o.result.State != dropwire.StateCompleted {
			t.Fatal(o.result)
		}
	}
	o := dragging(t)
	authorize(t, o)
	o.returned(dragDrop, 1)
	if !o.liveLocked(o.deadline.Add(-time.Millisecond)) || o.liveLocked(o.deadline) || o.result.State != dropwire.StateUnknown {
		t.Fatal("unread COPY reported complete or deadline ignored", o.result)
	}
	o = dragging(t)
	authorize(t, o)
	o.open(0)
	expiry := o.deadline
	o.observeRead(0, 0, 0, expiry.Add(-time.Second))
	if o.liveLocked(expiry) || o.result.Reason != dropwire.ReasonTimeout {
		t.Fatal("empty read refreshed grant")
	}
	o = dragging(t)
	authorize(t, o)
	o.HardDeadline = time.Now().Add(time.Second)
	if o.liveLocked(o.HardDeadline) || o.result.Reason != dropwire.ReasonLeaseExpired {
		t.Fatal("hard deadline extended")
	}
}
