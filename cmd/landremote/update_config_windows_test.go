package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUpdateConfigMigration(t *testing.T) {
	original := defaultUpdateRepo
	defaultUpdateRepo = "org/repo"
	defer func() { defaultUpdateRepo = original }()
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprint("shared=", shared), func(t *testing.T) {
			root := t.TempDir()
			machine := filepath.Join(root, "ProgramData")
			local := filepath.Join(root, "User")
			t.Setenv("ProgramData", machine)
			t.Setenv("LOCALAPPDATA", local)
			dir := filepath.Join(root, "custom")
			if shared {
				dir = filepath.Join(machine, "LandRemote")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(dir, updateConfigName)
			token := rand.Text()
			repo := "org/repo"
			if shared {
				repo = "Org/Repo"
			}
			data, _ := json.Marshal(map[string]string{"repo": repo, "token": token})
			if err := os.WriteFile(legacy, data, 0600); err != nil {
				t.Fatal(err)
			}
			u := newAppUpdater(t.Context(), dir)
			defer u.Close()
			if !u.Snapshot().HasToken || u.config.Token != token || u.Snapshot().Message != "" {
				t.Fatal("migration failed")
			}
			want := legacy
			if shared {
				want = filepath.Join(local, "LandRemote", updateConfigName)
				old, err := os.ReadFile(legacy)
				if err != nil || strings.TrimSpace(string(old)) != `{"repo":"Org/Repo"}` {
					t.Fatal("legacy PAT not scrubbed")
				}
			} else if _, err := os.Stat(local); !os.IsNotExist(err) {
				t.Fatal("custom state touched user path")
			}
			if u.path != want {
				t.Fatal("wrong path")
			}
			data, err := os.ReadFile(want)
			var stored storedUpdateConfig
			if err != nil || strings.Contains(string(data), token) || decodeQtJSON(data, &stored) != nil || stored.Version != 4 || !stored.AutoCheck || !stored.AutoDownload || stored.Repo != "org/repo" {
				t.Fatal("invalid encrypted storage")
			}
			blob, err := base64.StdEncoding.DecodeString(stored.ProtectedToken)
			if err != nil || len(blob) == 0 {
				t.Fatal("missing blob")
			}
			cfg, err := loadUpdateConfig(want, dir)
			if err != nil || cfg.Token != token {
				t.Fatal("DPAPI round trip failed")
			}
			blob[len(blob)-1] ^= 1
			stored.ProtectedToken = base64.StdEncoding.EncodeToString(blob)
			if writePreferenceJSON(want, ".config-*", stored) != nil {
				t.Fatal("fixture")
			}
			if _, err = loadUpdateConfig(want, dir); err == nil || strings.Contains(err.Error(), token) {
				t.Fatal("corrupt DPAPI blob accepted or leaked")
			}
		})
	}
}

func TestUpdateConfigValidation(t *testing.T) {
	u := testUpdater(t)
	for _, token := range []string{"a\tb", "a\nb", "a\rb", "a\x00b", "a\x7fb", strings.Repeat("x", maxUpdateToken+1)} {
		if u.SetConfig("org/test", token, false) == nil {
			t.Fatal("accepted invalid PAT")
		}
		blob, err := protectUpdateToken(token)
		if err != nil {
			t.Fatal(err)
		}
		if writePreferenceJSON(u.path, ".fixture-*", map[string]any{"schema_version": 2, "repo": "org/test", "protected_token": blob}) != nil {
			t.Fatal("fixture")
		}
		if _, err := loadUpdateConfig(u.path, filepath.Dir(u.path)); err == nil {
			t.Fatal("invalid decrypted PAT")
		}
	}
	for _, data := range []string{
		"{\"repo\":\"org/test\"}" + strings.Repeat(" ", maxUpdateConfig),
		"{\"repo\":\"org/..\"}",
		"{\"repo\":\"org/test\",\"token\":\"x\\ty\"}",
		"{\"schema_version\":2,\"repo\":\"org/test\",\"protected_token\":\"!\"}",
		"{\"schema_version\":2,\"repo\":\"org/test\",\"token\":\"plaintext\"}",
		"{\"schema_version\":4,\"repo\":\"org/test\",\"protected_token\":\"\"}",
	} {
		if os.WriteFile(u.path, []byte(data), 0600) != nil {
			t.Fatal("fixture")
		}
		if _, err := loadUpdateConfig(u.path, filepath.Dir(u.path)); err == nil {
			t.Fatal("bad config accepted")
		}
	}
}

func TestSharedMigrationSecurity(t *testing.T) {
	original := defaultUpdateRepo
	defaultUpdateRepo = "trusted/repo"
	defer func() { defaultUpdateRepo = original }()
	for _, retry := range []string{"load", "save"} {
		t.Run(retry, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ProgramData", dir)
			t.Setenv("LOCALAPPDATA", t.TempDir())
			path := filepath.Join(dir, updateConfigName)
			token := rand.Text()
			if err := writePreferenceJSON(path, ".legacy-*", legacyUpdateConfig{Repo: "other/project", Token: token}); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0400); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(path, 0600)
			u := newAppUpdater(t.Context(), dir)
			defer u.Close()
			s := u.Snapshot()
			if s.Repo != defaultUpdateRepo || !s.HasToken || !strings.Contains(s.Message, "非默认仓库") || !strings.Contains(s.Message, cleanupWarning) || strings.Contains(s.Message, token) || strings.Contains(s.Message, "other/project") {
				t.Fatal("unsafe migration or missing warning")
			}
			v := newAppUpdater(t.Context(), dir)
			defer v.Close()
			if s := v.Snapshot(); !strings.Contains(s.Message, cleanupWarning) || strings.Contains(s.Message, token) {
				t.Fatal("lost cleanup warning")
			}
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			if retry == "save" {
				if err := v.SetConfig("private/custom", "", false); err != nil || v.Snapshot().Message != "" {
					t.Fatal("save retry failed")
				}
			}
			if retry == "save" {
				if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), token) {
					t.Fatal("save did not scrub legacy token")
				}
			}
			w := newAppUpdater(t.Context(), dir)
			defer w.Close()
			want := defaultUpdateRepo
			if retry == "save" {
				want = "private/custom"
			}
			if s := w.Snapshot(); s.Repo != want || s.Message != "" || w.config.Token != token {
				t.Fatal("private config overwritten")
			}
			data, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(data), token) {
				t.Fatal("legacy plaintext remains")
			}
		})
	}
}

func TestExtendedProgramData(t *testing.T) {
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	for _, tc := range [][2]string{
		{`C:\ProgramData`, `\\?\C:\ProgramData\LandRemote`},
		{`\\?\C:\ProgramData`, `c:\programdata\LandRemote`},
		{`\\server\share\ProgramData`, `\\?\UNC\server\share\ProgramData\LandRemote`},
		{`\\?\UNC\server\share\ProgramData`, `\\server\share\ProgramData\LandRemote`},
	} {
		t.Setenv("ProgramData", tc[0])
		if got, err := updateConfigPath(tc[1]); err != nil || got != filepath.Join(local, "LandRemote", updateConfigName) {
			t.Fatalf("wrong destination %q: %v", got, err)
		}
	}
}

func TestInProgramDataAliases(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ProgramData Directory")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, root, alias string) {
		t.Helper()
		if !inProgramData(root, alias) || !inProgramData(alias, filepath.Join(root, "missing", "child")) ||
			!inProgramData(root, filepath.Join(alias, "missing", "child")) || inProgramData(alias, root+"-other") {
			t.Fatal("incorrect path containment", comparisonPath(root), comparisonPath(alias), comparisonPath(filepath.Join(alias, "missing", "child")), comparisonPath(root+"-other"))
		}
	}
	check(t, root, strings.ToUpper(root))
	check(t, root, `\\?\`+root)
	check(t, `\\?\UNC\server\share\ProgramData`, `\\server\share\programdata`)
	t.Run("short", func(t *testing.T) {
		ptr, err := windows.UTF16PtrFromString(root)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]uint16, 32768)
		n, err := windows.GetShortPathName(ptr, &buf[0], uint32(len(buf)))
		if err != nil || n >= uint32(len(buf)) {
			t.Fatal(n, err)
		}
		short := windows.UTF16ToString(buf[:n])
		if strings.EqualFold(short, root) {
			t.Skip("8.3 names disabled on temp volume")
		}
		check(t, root, short)
		check(t, root, `\\?\`+short)
		check(t, filepath.Join(root, "ProgramData"), filepath.Join(short, "PROGRAMDATA"))
	})
}
