package winclipboard

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"landremote/internal/clipboardwire"
)

func TestOfferWatermarkQueuedPublication(t *testing.T) {
	caps := clipboardwire.FileCapabilities{Version: 2, LazyFiles: true, FileRevoke: true}
	m := NewDelayedFileOfferManager(caps, caps)
	m.SetPolicy(fileTestGrant())
	defer m.Revoke()
	o := fileTestOffer()
	push := func(frame []byte) (*clipboardwire.FileOffer, error) {
		return m.PushRemoteOffer(t.Context(), frame, time.Minute, filePullFunc(zeroRange), nil)
	}
	frames := func() [][]byte {
		v, e := clipboardwire.EncodeFileOffer(o)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	if err := m.InstallRemote(t.Context(), o, time.Minute, filePullFunc(zeroRange), nil); err != nil {
		t.Fatal(err)
	}
	previous := o.OfferID
	o.OfferID.UpdateID++
	candidate, err := push(frames()[0])
	if err != nil || candidate == nil {
		t.Fatal(candidate, err)
	}
	lease, err := m.lease(candidate.OfferID)
	if err != nil {
		t.Fatal(err)
	}
	o.OfferID.UpdateID++
	for i := range 80 {
		o.Entries = append(o.Entries, clipboardwire.FileDescriptorEntry{Name: fmt.Sprint(i) + strings.Repeat("x", 200)})
	}
	parts := frames()
	if len(parts) < 2 {
		t.Fatal("expected multiple fragments")
	}
	if got, err := push(parts[0]); got != nil || err != nil {
		t.Fatal(got, err)
	}
	if lease.Err() == nil || m.CommitRemote(candidate.OfferID) == nil {
		t.Fatal("superseded queued installation survived")
	}
	if err := m.ApplyFileRevoke(clipboardwire.FileRevoke{OfferID: o.OfferID, Reason: clipboardwire.RevokeReplaced}); err != nil {
		t.Fatal(err)
	}
	for _, part := range parts {
		if _, err := push(part); err != clipboardwire.ErrFileStale {
			t.Fatal("replayed or continued revoked offer", err)
		}
	}
	if _, err := m.Descriptor(previous); err != nil {
		t.Fatal("lost published offer", err)
	}
	o.OfferID.UpdateID++
	for _, part := range frames() {
		if _, err := push(part); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.CommitRemote(o.OfferID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Descriptor(previous); err == nil {
		t.Fatal("old grant survived replacement")
	}
}
