package releasesig

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestB2DescriptorBinding(t *testing.T) {
	priv := testReleaseKey("B2 signed metadata")
	keys := []ed25519.PublicKey{priv.Public().(ed25519.PublicKey)}
	const tag = "v0.2.2"
	release, err := DescribeB2(tag, strings.NewReader("setup"))
	if err != nil {
		t.Fatal(err)
	}
	descriptor, _ := json.Marshal(release)
	verify := func(raw []byte, mutate func(string) string) error {
		sums := fmt.Sprintf("%s  %s\r\n%s *%s\r\n", release.SHA256, release.Installer, sumsHash(raw), B2DescriptorName(tag))
		if mutate != nil {
			sums = mutate(sums)
		}
		sig, _, err := SignSums(priv, tag, []byte(sums), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, err = VerifyB2Release(keys, tag, []byte(sums), sig, raw)
		return err
	}
	if err := verify(descriptor, nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []func(*B2Release){
		func(d *B2Release) { d.Schema = 2 }, func(d *B2Release) { d.Product = "Other" }, func(d *B2Release) { d.Channel = "unofficial" },
		func(d *B2Release) { d.Version = "0.2.1" }, func(d *B2Release) { d.Platform = "windows/arm64" }, func(d *B2Release) { d.Layout++ },
		func(d *B2Release) { d.MinimumReader = 1 }, func(d *B2Release) { d.Installer = "LandRemote-Setup-0.2.2-x64.exe" },
		func(d *B2Release) { d.Size = 0 }, func(d *B2Release) { d.Size = MaxB2InstallerSize + 1 }, func(d *B2Release) { d.SHA256 = strings.Repeat("0", 64) },
	} {
		d := release
		bad(&d)
		raw, _ := json.Marshal(d)
		if verify(raw, nil) == nil {
			t.Fatalf("accepted %+v", d)
		}
	}
	for _, bad := range []func(string) string{
		func(s string) string { return s + s },
		func(s string) string { return strings.Split(s, "\r\n")[0] },
		func(s string) string { return strings.ReplaceAll(s, "B2-", "") },
		func(s string) string { return strings.ReplaceAll(s, "Setup", "SETUP") },
		func(s string) string { return s + strings.Repeat(" ", MaxB2SumsSize) },
		func(s string) string { return s + release.SHA256 + "  LandRemote-Setup-0.2.2-x64.exe\n" },
	} {
		if verify(descriptor, bad) == nil {
			t.Fatal("accepted malformed signed SUMS")
		}
	}
	for _, field := range []string{`"schema":1`, `"Schema":1`, `"other":true`} {
		if verify([]byte("{"+field+","+string(descriptor[1:])), nil) == nil {
			t.Fatal("accepted duplicate, aliased or extra descriptor field")
		}
	}
}

func TestManifestVersions(t *testing.T) {
	priv := testReleaseKey("manifest V2")
	pub := priv.Public().(ed25519.PublicKey)
	pubs := []ed25519.PublicKey{pub}
	now := time.Date(2026, 12, 21, 12, 34, 56, 0, time.FixedZone("offset", 3600))
	sums := []byte("checksums\r\n")
	tag := "v1.2.3-alpha.4+build.0"
	v1, _, err := SignSums(priv, tag, sums, now)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyManifest(pubs, tag, sums, v1)
	if err != nil || verified.SecurityCritical || verified.Format != FormatV1 {
		t.Fatal(verified, err)
	}
	reject := func(raw string) {
		t.Helper()
		if _, err := VerifyManifest(pubs, tag, sums, []byte(raw)); err == nil {
			t.Fatal("accepted malformed manifest", raw)
		}
	}
	reject(strings.Replace(string(v1), "{", `{"security_critical":false,`, 1))
	for _, critical := range []bool{true, false} {
		data, err := SignManifestV2(priv, tag, now, sums, critical)
		if err != nil {
			t.Fatal(err)
		}
		var env ManifestEnvelopeV2
		if json.Unmarshal(data, &env) != nil {
			t.Fatal("bad output")
		}
		sig, _ := base64.StdEncoding.DecodeString(env.Signature)
		bit := "0"
		if critical {
			bit = "1"
		}
		payload := "landremote-release-sig-v2\ned25519\n1.2.3-alpha.4+build.0\n" + KeyID(pub) + "\n2026-12-21T11:34:56Z\n" + sumsHash(sums) + "\nsecurity_critical=" + bit + "\n"
		if !ed25519.Verify(pub, []byte(payload), sig) {
			t.Fatal("wrong V2 payload")
		}
		m, err := VerifyManifest(pubs, tag, sums, data)
		if err != nil || m.SecurityCritical != critical || m.Format != FormatV2 || m.Version != tag[1:] {
			t.Fatal(m, err)
		}
		if _, err = VerifySums(pubs, tag, sums, data); err == nil {
			t.Fatal("V2 treated as V1")
		}
		if _, err = VerifyManifest(pubs, tag, []byte("tampered"), data); err == nil {
			t.Fatal("tampered sums")
		}
		for _, wire := range []string{string(data), string(v1)} {
			reject(wire + "{}")
			reject(wire + strings.Repeat(" ", MaxSignatureFileSize))
			reject(strings.Replace(wire, "ed25519", "ed\xff25519", 1))
			for _, key := range []string{"version", "VERSION", "unknown", `ver\u0073ion`} {
				reject(strings.Replace(wire, "{", `{"`+key+`":"1.2.3-alpha.4+build.0",`, 1))
			}
		}
		for _, invalid := range []string{`"true"`, "1", "null", "{}", "[]", map[bool]string{true: "false", false: "true"}[critical]} {
			reject(strings.Replace(string(data), map[bool]string{true: "true", false: "false"}[critical], invalid, 1))
		}
		reject(strings.Replace(string(data), "security_critical", "Security_Critical", 1))
		reject(strings.Replace(string(data), FormatV2, FormatV1, 1))
		var fields map[string]any
		json.Unmarshal(data, &fields)
		for key, value := range fields {
			delete(fields, key)
			raw, _ := json.Marshal(fields)
			reject(string(raw))
			fields[key] = nil
			raw, _ = json.Marshal(fields)
			reject(string(raw))
			fields[key] = value
		}
	}
	for _, invalid := range []string{"v01.0.0", "1.2.3-01", "1.2.3+" + strings.Repeat("x", 123), "vv1.0.0", "v1.0"} {
		if _, err := SignManifestV2(priv, invalid, now, sums, false); err == nil {
			t.Fatal(invalid)
		}
	}
}
