package clipboardwire

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestFileRevoke(t *testing.T) {
	for reason := RevokeReplaced; reason <= RevokeUnverifiable; reason++ {
		v := FileRevoke{testRef, reason}
		b, err := EncodeFileRevoke(v)
		if err != nil || len(b) != 45 || !IsFileFrame(b) || b[1] != 0x15 || b[44] != byte(reason) {
			t.Fatal(err, b)
		}
		if got, e := DecodeFileRevoke(b); e != nil || got != v {
			t.Fatal(got, e)
		}
		if _, e := DecodeFileFrame(b); e == nil {
			t.Fatal("revoke decoded as range")
		}
		for _, i := range []int{0, 1, 2, 3, 36, 43, 44} {
			bad := bytes.Clone(b)
			bad[i] ^= 0xff
			if _, e := DecodeFileRevoke(bad); e == nil {
				t.Fatal("accepted malformed revoke", i)
			}
		}
		for _, bad := range [][]byte{b[:44], append(b, 0), append(b[:44:44], 0)} {
			if _, e := DecodeFileRevoke(bad); e == nil {
				t.Fatal("accepted malformed body")
			}
		}
	}
}

func TestOfferWatermark(t *testing.T) {
	var a OfferIngress
	o := FileOffer{OfferID: testRef}
	for i := range 80 {
		o.Entries = append(o.Entries, FileDescriptorEntry{Name: fmt.Sprint(i) + strings.Repeat("x", 200)})
	}
	frames, _ := EncodeFileOffer(o)
	if _, e := a.Push(frames[0][:100]); e == nil || a.Seen.UpdateID != 0 {
		t.Fatal("bad first advanced mark")
	}
	if _, e := a.Push(frames[0]); e != nil {
		t.Fatal(e)
	}
	future := testRef
	future.UpdateID++
	if a.Revoke(future) || !a.Revoke(testRef) || a.Revoke(testRef) {
		t.Fatal("mismatched revoke")
	}
	for _, b := range frames {
		if _, e := a.Push(b); e != ErrFileStale {
			t.Fatal("late fragment", e)
		}
	}
	o.OfferID = future
	frames, _ = EncodeFileOffer(o)
	for _, b := range frames {
		if _, e := a.Push(b); e != nil {
			t.Fatal(e)
		}
	}
	if a.Commit(testRef) == nil || a.Commit(future) != nil || a.Revoke(testRef) || !a.Revoke(future) || a.Commit(future) == nil {
		t.Fatal("stale commit")
	}
	if _, e := a.Push(frames[0]); e != ErrFileStale {
		t.Fatal("replay", e)
	}
}
