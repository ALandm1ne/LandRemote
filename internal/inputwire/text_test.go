package inputwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

func TestTextCommitGolden(t *testing.T) {
	cases := loadCases(t, "inputwire-text")
	if cases.Kind != MsgTextCommit || len(cases.Valid) != 3 {
		t.Fatal("text protocol drift")
	}
	for i, tc := range cases.Valid {
		b := tc.bytes(t)
		x, err := DecodeTextCommit(false, b)
		epoch, serial := uint64(1), uint64(i+1)
		if i == 2 {
			epoch, serial = 0x0102030405060708, 0xa1a2a3a4a5a6a7a8
		}
		if err != nil || x.InputEpoch != epoch || x.CommitSerial != serial || string(x.UTF8) != tc.Text {
			t.Fatal(tc.Name, err)
		}
		enc, err := EncodeTextCommit(x)
		if err != nil || !bytes.Equal(enc, b) {
			t.Fatalf("%s: %x %v", tc.Name, enc, err)
		}
		if _, err := DecodeTextCommit(true, b); err != ErrWire {
			t.Fatal("string message")
		}
		for n := range b {
			if _, err := DecodeTextCommit(false, b[:n]); err != ErrWire {
				t.Fatal("truncated message", n)
			}
		}
		clear(b)
		if string(x.UTF8) != tc.Text {
			t.Fatal("borrowed receive buffer")
		}
		clear(x.UTF8)
		if !bytes.Equal(enc, tc.bytes(t)) {
			t.Fatal("borrowed caller buffer")
		}
	}
	for _, tc := range cases.Invalid {
		if _, err := DecodeTextCommit(false, tc.bytes(t)); err != ErrWire {
			t.Fatal(tc.Name)
		}
	}
}

func TestTextWireLimits(t *testing.T) {
	for _, n := range []int{0, 1, 64, 65, 256, 257, 4096, 4097, 65537} {
		data := bytes.Repeat([]byte{'x'}, n)
		b, err := EncodeTextCommit(TextCommit{1, 2, data})
		want := n >= 1 && n <= 4096
		if (err == nil) != want {
			t.Fatalf("encode %d: %v", n, err)
		}
		if want && len(b) != 19+n {
			t.Fatal("incorrect record length")
		}
		packet := make([]byte, 19+n)
		packet[0], packet[8], packet[16] = 11, 1, 2
		be.PutUint16(packet[17:], uint16(n))
		copy(packet[19:], data)
		if _, err := DecodeTextCommit(false, packet); (err == nil) != want {
			t.Fatalf("decode %d: %v", n, err)
		}
		if (ValidateSafeTextInput(data) == nil) != (n >= 1 && n <= 64) {
			t.Fatal("interactive limits", n)
		}
	}
	for _, x := range []TextCommit{{0, 1, []byte("x")}, {1, 0, []byte("x")}, {1, 2, []byte("\xed\xa0\x80")}} {
		if _, err := EncodeTextCommit(x); err != ErrWire {
			t.Fatal("encoded invalid record")
		}
	}
}

func TestUnicodePolicyGolden(t *testing.T) {
	cases := loadCases(t, "unicode-policy")
	if cases.UnicodeVersion != unicode.Version {
		t.Fatalf("review Unicode policy for Go's version %s", unicode.Version)
	}
	for _, tc := range cases.Valid {
		if err := ValidateSafeTextInput(tc.bytes(t)); err != nil {
			t.Error(tc.Name, err)
		}
	}
	for _, tc := range cases.Invalid {
		if err := ValidateSafeTextInput(tc.bytes(t)); err != ErrWire {
			t.Error(tc.Name, err)
		}
	}
	// The fixture pins each range count and pair of endpoints as BE u32s.
	h := sha256.New()
	for _, rr := range []runeRanges{prepend, indicLinker, indicConsonant, spacingExclusions, pictographic} {
		h.Write(be.AppendUint32(nil, uint32(len(rr))))
		for i, p := range rr {
			if p[0] > p[1] || i > 0 && rr[i-1][1] >= p[0] {
				t.Fatal("invalid range", p)
			}
			h.Write(be.AppendUint32(nil, uint32(p[0])))
			h.Write(be.AppendUint32(nil, uint32(p[1])))
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != cases.RangesSHA256 {
		t.Fatalf("supplemental property digest: %s", got)
	}
}

func TestValidateSafeTextInput(t *testing.T) {
	for _, r := range [][2]rune{
		{0, 31}, {0x7f, 0x9f}, {0x061c, 0x061c}, {0x200b, 0x200b}, {0x200e, 0x200f}, {0x2028, 0x202e}, {0x2066, 0x2069},
		{0xfeff, 0xfeff}, {0xfdd0, 0xfdef}, {0xe000, 0xf8ff}, {0xf0000, 0xffffd}, {0x100000, 0x10fffd},
	} {
		for _, cp := range []rune{r[0], (r[0] + r[1]) / 2, r[1]} {
			if ValidateSafeTextInput([]byte("a"+string(cp)+"z")) == nil {
				t.Errorf("accepted %U", cp)
			}
		}
	}
	for plane := rune(0); plane <= 16; plane++ {
		for _, low := range []rune{0xfffe, 0xffff} {
			cp := plane<<16 | low
			if ValidateSafeTextInput([]byte("a"+string(cp))) == nil {
				t.Errorf("accepted %U", cp)
			}
		}
	}
	for _, s := range []string{"", "\xed\xbf\xbf", "\xff", "\xf4\x90\x80\x80", "x\u200d", "x\ufe0f\ufe0e", "a\u200cب", strings.Repeat("x", 257), strings.Repeat("🙂", 33), strings.Repeat("क्", 8) + "क", "x" + strings.Repeat("\U0001d165", 8)} {
		if ValidateSafeTextInput([]byte(s)) == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{"“שלום”", "مرحبا", "ک\u200cک", "✈️", strings.Repeat("你", 64), strings.Repeat("क्", 7) + "क", strings.Repeat("a\u0301", 32)} {
		if err := ValidateSafeTextInput([]byte(s)); err != nil {
			t.Errorf("rejected %q", s)
		}
	}
}

func FuzzTextCommit(f *testing.F) {
	for _, s := range []string{"x", "你好", "🙂", "�", "\u0000", "\xed\xa0\x80", strings.Repeat("x", 4096)} {
		f.Add([]byte(s))
		if b, err := EncodeTextCommit(TextCommit{1, 2, []byte(s)}); err == nil {
			f.Add(b)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if x, err := DecodeTextCommit(false, b); err == nil {
			enc, err := EncodeTextCommit(x)
			if err != nil || !bytes.Equal(enc, b) || len(x.UTF8) == 0 || len(x.UTF8) > 4096 || !utf8.Valid(x.UTF8) {
				t.Fatal("non-canonical decode")
			}
		}
		if err := ValidateSafeTextInput(b); err == nil {
			if len(b) == 0 || len(b) > 256 || !utf8.Valid(b) || len(utf16.Encode([]rune(string(b)))) > 64 {
				t.Fatal("unsafe text")
			}
			enc, err := EncodeTextCommit(TextCommit{1, 2, b})
			if err != nil {
				t.Fatal(err)
			}
			x, err := DecodeTextCommit(false, enc)
			if err != nil || !bytes.Equal(x.UTF8, b) {
				t.Fatal("changed text")
			}
		}
	})
}
