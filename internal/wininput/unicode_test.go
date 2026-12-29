package wininput

import (
	"strings"
	"testing"
)

func TestUnicodeActions(t *testing.T) {
	a, err := UnicodeActions([]byte("🙂"))
	if err != nil || len(a) != 4 || a[0].Scan != 0xd83d || a[2].Scan != 0xde42 {
		t.Fatal(err)
	}
	for i, r := range a {
		if r.Type != keyboard || r.VK != 0 || r.Flags != unicodeKey|uint32(i%2)*keyUp {
			t.Fatal(i)
		}
	}
	if _, err := UnicodeActions([]byte(strings.Repeat("x", 65))); err == nil {
		t.Fatal("over limit")
	}
}
