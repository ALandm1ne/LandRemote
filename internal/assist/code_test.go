package assist

import (
	"testing"
	"time"
)

func TestIDsAndCodes(t *testing.T) {
	for range 128 {
		id, err := GenerateID()
		if err != nil || len(id) != 9 || id[0] == '0' {
			t.Fatalf("GenerateID = %q, %v", id, err)
		}
		if normalized, err := NormalizeID(FormatID(id)); err != nil || normalized != id {
			t.Fatal("generated ID did not round trip")
		}
		code, err := GenerateCode()
		if err != nil {
			t.Fatal(err)
		}
		if normalized, err := NormalizeCode(code); err != nil || normalized != code {
			t.Fatal("generated code did not round trip")
		}
	}
	if FormatID("000000000") != "000 000 000" || FormatID("bad") != "" {
		t.Fatal("ID display")
	}
	for _, bad := range []string{"\t123456789", "1000000000", "1234-56789", "123　456789", "1234۵6789", ""} {
		if _, err := NormalizeID(bad); err == nil {
			t.Fatalf("accepted ID %q", bad)
		}
	}
	for _, bad := range []string{"ABCD234", "abcd23456", "oBCDe234", "1ABCDEFG", "0ABCDEFG", "ABCDEFGI", "ABCD\t2345", "ABCD\u00a02345", "KBCDEFG2", ""} {
		if _, err := NormalizeCode(bad); err == nil {
			t.Fatalf("accepted code %q", bad)
		}
	}
	if got, err := NormalizeCode(" z y x w-9876 "); err != nil || got != "ZYXW9876" {
		t.Fatalf("NormalizeCode = %q, %v", got, err)
	}
}

func TestRefreshPolicies(t *testing.T) {
	for p, want := range map[string]time.Duration{"after_session": 0, "hourly": time.Hour, "every_12h": 12 * time.Hour, "every_24h": 24 * time.Hour, "off": 0} {
		if !ValidRefreshPolicy(p) || RefreshInterval(p) != want {
			t.Fatalf("policy %s", p)
		}
	}
	for _, p := range []string{"", "never", "HOURLY", " off"} {
		if ValidRefreshPolicy(p) || RefreshInterval(p) != 0 {
			t.Fatalf("accepted policy %q", p)
		}
	}
}
