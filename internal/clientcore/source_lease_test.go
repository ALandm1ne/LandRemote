package clientcore

import (
	"testing"
	"time"

	"landremote/internal/media"
)

func TestControlSourceLeaseExpiry(t *testing.T) {
	now := time.Unix(77, 0)
	var l sourceLease
	q, err := l.probe(now)
	checkControl(t, err)
	b, err := media.EncodeSourceLease(q)
	if err != nil || len(b) != 32 {
		t.Fatal("probe")
	}
	q.State, q.SourceRevision, q.DisplayRevision = media.LeaseRunning, 7, 5
	if !l.accept(q, now.Add(1700*time.Millisecond)) || l.accept(q, now.Add(1900*time.Millisecond)) || !l.expired(now.Add(2*time.Second)) {
		t.Fatal("expiry was renewed")
	}
	l = sourceLease{}
	for range 8 {
		_, err = l.probe(now)
		checkControl(t, err)
	}
	if _, err = l.probe(now); err == nil {
		t.Fatal("too many probes")
	}
	if l.accept(media.SourceLease{State: media.LeaseRevoked, MediaEpoch: 1}, now) || !l.revoked || l.accept(q, now) {
		t.Fatal("revocation not terminal")
	}
}
