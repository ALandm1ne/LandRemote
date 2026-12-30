package assist

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInviteVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/invite-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	type vector struct {
		Name string `json:"name"`
		Text string `json:"text"`
		ID   string `json:"id"`
		Code string `json:"code"`
	}
	var vectors struct {
		Valid   []vector `json:"valid"`
		Invalid []vector `json:"invalid"`
	}
	if err := json.Unmarshal(raw, &vectors, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Valid) == 0 || len(vectors.Invalid) == 0 {
		t.Fatal("incomplete invite vectors")
	}
	for _, tc := range vectors.Valid {
		t.Run("valid/"+tc.Name, func(t *testing.T) {
			id, code, ok := ParseInvite(tc.Text)
			if !ok || id != tc.ID || code != tc.Code {
				t.Fatalf("got %q, %q, %t", id, code, ok)
			}
			msg, err := FormatInvite(id, code)
			if err != nil {
				t.Fatal(err)
			}
			if i, c, ok := ParseInvite(msg); !ok || i != id || c != code {
				t.Fatal("invite did not round trip")
			}
		})
	}
	for _, tc := range vectors.Invalid {
		t.Run("invalid/"+tc.Name, func(t *testing.T) {
			if id, code, ok := ParseInvite(tc.Text); ok || id != "" || code != "" {
				t.Fatalf("unexpected credentials %q, %q, %t", id, code, ok)
			}
		})
	}
}

func TestInviteExactTemplateAndLimits(t *testing.T) {
	want := "【LandRemote】完整复制本消息，打开 LandRemote「远程协助」即可对我发起远程协助\n设备ID：976 035 642\n设备验证码：ABCD2345"
	if got, err := FormatInvite("976 035642", "abcd-2345"); err != nil || got != want {
		t.Fatalf("FormatInvite = %q, %v", got, err)
	}
	for _, bad := range [][2]string{{"123", "ABCD2345"}, {"123456789", "ABCDEO01"}} {
		if got, err := FormatInvite(bad[0], bad[1]); err == nil || got != "" {
			t.Fatal("formatted invalid credentials")
		}
	}
	prefix := want + "\n"
	runes := prefix + strings.Repeat("x", 4096-utf8.RuneCountInString(prefix))
	full := prefix + strings.Repeat("字", (8192-len(prefix))/3)
	full += strings.Repeat("x", 8192-len(full))
	for _, exact := range []string{runes, full} {
		if _, _, ok := ParseInvite(exact); !ok {
			t.Fatal("rejected exact limit")
		}
		if _, _, ok := ParseInvite(exact + "x"); ok {
			t.Fatal("accepted oversized invite")
		}
	}
	for _, r := range "\x00\ufeff\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069\u200e\u200f\u200b\u200c\u200d\u2060" {
		t.Run(fmt.Sprintf("reject-%U", r), func(t *testing.T) {
			if _, _, ok := ParseInvite(prefix + "footer" + string(r)); ok {
				t.Fatal("accepted control character")
			}
		})
	}
	if _, _, ok := ParseInvite(prefix + "\xff"); ok {
		t.Fatal("accepted invalid UTF-8")
	}
}
