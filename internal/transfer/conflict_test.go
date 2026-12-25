package transfer

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestConflictPolicyEncoding(t *testing.T) {
	var zero ConflictPolicy
	if zero != ConflictRename {
		t.Fatal("unsafe default")
	}
	for policy, s := range map[ConflictPolicy]string{
		ConflictRename: "rename", ConflictOverwrite: "overwrite", ConflictSkip: "skip",
	} {
		text, err := policy.MarshalText()
		if err != nil || policy.Validate() != nil || string(text) != s || policy.String() != s {
			t.Fatalf("policy %d: text %q, error %v", policy, text, err)
		}
		b, err := json.Marshal(policy)
		if err != nil || string(b) != `"`+s+`"` {
			t.Fatalf("policy %d: JSON %s, error %v", policy, b, err)
		}
		got := ConflictPolicy(255)
		if err := json.Unmarshal(b, &got); err != nil || got != policy {
			t.Fatal(got, err)
		}
	}
	for _, raw := range []string{`"unknown"`, `"Overwrite"`, `"skip "`, `""`, `null`, `1`, `{}`} {
		got := ConflictSkip
		if err := json.Unmarshal([]byte(raw), &got); err == nil || got != ConflictSkip {
			t.Fatalf("invalid policy %s changed value to %v or was accepted", raw, got)
		}
	}
	bad := ConflictPolicy(255)
	if _, err := json.Marshal(bad); err == nil || bad.Validate() == nil {
		t.Fatal("accepted unknown policy")
	}
}

func TestResolveDestinationPath(t *testing.T) {
	dir := filepath.Join("dir", "sub")
	for _, tc := range []struct {
		name, want string
		policy     ConflictPolicy
		occupied   int
		skip       bool
	}{
		{"report", "report", ConflictRename, 0, false},
		{"report", "report", ConflictSkip, 0, false},
		{"report", "report", ConflictOverwrite, 0, false},
		{"report", "report", ConflictOverwrite, 1, false},
		{"report", "report", ConflictSkip, 1, true},
		{"report", "report (1)", ConflictRename, 1, false},
		{".profile", ".profile (2)", ConflictRename, 2, false},
		{"archive.tar.gz", "archive.tar (3).gz", ConflictRename, 3, false},
		{"index.txt", "index (9999).txt", ConflictRename, 9999, false},
	} {
		calls := 0
		got, skip, renamed, err := ResolveDestinationPath(dir, tc.name, tc.policy, func(p string) (bool, error) {
			if filepath.Dir(p) != dir || (calls == 0 && filepath.Base(p) != tc.name) {
				t.Fatal("unexpected lookup", p)
			}
			calls++
			return calls <= tc.occupied, nil
		})
		if err != nil || got != filepath.Join(dir, tc.want) || skip != tc.skip || renamed != (tc.name != tc.want) {
			t.Fatalf("%+v: %q skip=%t renamed=%t error=%v", tc, got, skip, renamed, err)
		}
	}
	for _, base := range []string{strings.Repeat("界", 80), "a." + strings.Repeat("é", 119)} {
		got, _, renamed, err := ResolveDestinationPath(dir, base, ConflictRename, func(p string) (bool, error) {
			return filepath.Base(p) == base, nil
		})
		if err != nil || !renamed || ValidateFileName(filepath.Base(got)) != nil || !strings.Contains(got, " (1)") {
			t.Fatal("long Unicode name", got, err)
		}
	}
}

func TestResolveDestinationPathErrors(t *testing.T) {
	unexpected := func(string) (bool, error) {
		t.Fatal("lookup before validation")
		return false, nil
	}
	for _, name := range []string{"", "../f", `..\f`, `D:\f`, "file:stream", "CON.txt", "abc.", "a\x00b"} {
		if _, _, _, err := ResolveDestinationPath(".", name, ConflictOverwrite, unexpected); !errors.Is(err, ErrInvalidName) {
			t.Fatal(name, err)
		}
	}
	if _, _, _, err := ResolveDestinationPath(".", "a", 255, unexpected); err == nil {
		t.Fatal("unknown policy")
	}
	if _, _, _, err := ResolveDestinationPath(".", "a", ConflictRename, nil); err == nil {
		t.Fatal("missing lookup")
	}
	for _, policy := range []ConflictPolicy{ConflictRename, ConflictSkip, ConflictOverwrite} {
		want := errors.New("lookup failed")
		got, skip, renamed, err := ResolveDestinationPath(".", "a", policy, func(p string) (bool, error) {
			if policy == ConflictRename && p == "a" {
				return true, nil
			}
			return true, want
		})
		if !errors.Is(err, want) || got != "" || skip || renamed {
			t.Fatal(policy, got, skip, renamed, err)
		}
	}
	calls := 0
	got, skip, renamed, err := ResolveDestinationPath(".", "a", ConflictRename, func(string) (bool, error) {
		calls++
		return true, nil
	})
	if !errors.Is(err, ErrLimitExceeded) || calls != 10000 || got != "" || skip || renamed {
		t.Fatal(calls, got, skip, renamed, err)
	}
}
