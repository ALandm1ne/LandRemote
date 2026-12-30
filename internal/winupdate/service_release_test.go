package winupdate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"landremote/internal/releasesig"
)

const (
	serviceCurrent = "0.3.5"
	serviceTarget  = "0.3.6"
)

func signedServiceFixture(t *testing.T) (ServiceEvidence, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	before := ReleasePublicKeys
	ReleasePublicKeys = releasesig.FormatPublicKey(pub)
	t.Cleanup(func() { ReleasePublicKeys = before })
	size := uint64(1)
	hash := serviceDigest([]byte("a"))
	inv := serviceInventory{1, "LandRemote", "stable", "windows", "amd64", serviceTarget, "inno-service-v1", "x86", 1, 1, []inventoryFile{
		{"landremote-qt.exe", &size, hash, "qt_frontend", serviceTarget},
		{"landremote-service.exe", &size, hash, "backend", serviceTarget},
		{"landremote-update.exe", &size, hash, "update_helper", serviceTarget},
		{"landremote.exe", &size, hash, "backend", serviceTarget},
		{"plugins/test.dll", &size, hash, "plugin", ""},
	}}
	d, err := releasesig.DescribeB2(serviceTarget, strings.NewReader("synthetic installer"))
	if err != nil {
		t.Fatal(err)
	}
	var e ServiceEvidence
	e.Descriptor, err = json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	e.Inventory, err = json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	e.Sums = []byte(fmt.Sprintf("%s  %s\n%s  %s\n%s  %s\n", serviceDigest(e.Descriptor), releasesig.B2DescriptorName(d.Version),
		d.SHA256, d.Installer, serviceDigest(e.Inventory), ServiceInventoryName(d.Version)))
	e.Signature, err = releasesig.SignManifestV2(priv, d.Version, time.Now(), e.Sums, true)
	if err != nil {
		t.Fatal(err)
	}
	return e, priv
}

func TestServiceVersionRequiresStrictIncrease(t *testing.T) {
	for _, s := range []string{"", "v0.3.6", "0.03.6", "0.3.6 ", "0.3.6-rc.1", "0.3.6+build", "0.3.6.0", "0.3.4", "0.3.5", "65536.0.0", "0.3.+6"} {
		if CheckServiceUpgrade(serviceCurrent, s) == nil {
			t.Errorf("accepted %q", s)
		}
	}
	if CheckServiceUpgrade("bad", serviceTarget) == nil || CheckServiceUpgrade(serviceCurrent, "65535.65535.65535") != nil {
		t.Fatal("invalid stable comparison")
	}
}

func TestServiceReleaseIndependentVerification(t *testing.T) {
	e, key := signedServiceFixture(t)
	got, err := VerifyServiceRelease(serviceCurrent, serviceTarget, e)
	if err != nil || !got.SecurityCritical || !validHex(got.CandidateID, 32) || got.InventorySHA256 != serviceDigest(e.Inventory) {
		t.Fatal(got, err)
	}
	keys, _ := releasesig.ParsePublicKeys(ReleasePublicKeys)
	if _, err := VerifyServiceBundle(keys, "v"+serviceTarget, e.Sums, e.Signature, e.Descriptor); err != nil {
		t.Fatal(err)
	}
	notCritical := e
	notCritical.Signature, err = releasesig.SignManifestV2(key, serviceTarget, time.Now(), e.Sums, false)
	if err != nil {
		t.Fatal(err)
	}
	next, err := VerifyServiceRelease(serviceCurrent, serviceTarget, notCritical)
	if err != nil || next.CandidateID == got.CandidateID || next.SecurityCritical {
		t.Fatal(next, err)
	}
	v1, _, err := releasesig.SignSums(key, serviceTarget, e.Sums, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*ServiceEvidence){
		func(e *ServiceEvidence) { e.Signature = v1 },
		func(e *ServiceEvidence) { e.Signature = nil },
		func(e *ServiceEvidence) { e.Signature = bytes.ReplaceAll(e.Signature, []byte("true"), []byte("false")) },
		func(e *ServiceEvidence) { e.Sums = append(bytes.Clone(e.Sums), '\n') },
		func(e *ServiceEvidence) { e.Descriptor = append(bytes.Clone(e.Descriptor), ' ') },
		func(e *ServiceEvidence) { e.Inventory = append(bytes.Clone(e.Inventory), ' ') },
		func(e *ServiceEvidence) { e.Inventory = nil },
	} {
		bad := e
		change(&bad)
		if _, err := VerifyServiceRelease(serviceCurrent, serviceTarget, bad); err == nil {
			t.Fatal("accepted changed or incomplete evidence")
		}
	}
	for _, suffix := range []string{"\n", string(e.Sums), "trailing bytes"} {
		invalid := e
		invalid.Sums = append(bytes.Clone(invalid.Sums), suffix...)
		invalid.Signature, _ = releasesig.SignManifestV2(key, serviceTarget, time.Now(), invalid.Sums, true)
		if _, err := VerifyServiceRelease(serviceCurrent, serviceTarget, invalid); err == nil {
			t.Fatal("accepted non-canonical signed SUMS")
		}
	}
	ReleasePublicKeys = ""
	if _, err := VerifyServiceRelease(serviceCurrent, serviceTarget, e); err == nil {
		t.Fatal("no build trust key")
	}
}

func TestServiceInventoryUnsafePathsAndMissingFiles(t *testing.T) {
	e, _ := signedServiceFixture(t)
	for _, name := range []string{"../escape", "C:/path", "a//b", "a./file", "dir/CON.txt", "NUL", "lpt9.exe", "dir/name:stream", "a\\b", "名字.dll", "./file", "dir/..", "/absolute", "a\nb", "file. ", "dev/aux .dll"} {
		if safeInventoryPath(name) {
			t.Errorf("unsafe path %q", name)
		}
	}
	for _, change := range []func(*serviceInventory){
		func(i *serviceInventory) { i.Files = i.Files[1:] },
		func(i *serviceInventory) { i.Files[0].Size = nil },
		func(i *serviceInventory) { i.Files[0].SHA256 = strings.ToUpper(i.Files[0].SHA256) },
		func(i *serviceInventory) { i.Files[2].Version = serviceCurrent },
		func(i *serviceInventory) { i.Files[3].Role = "plugin" },
		func(i *serviceInventory) { i.Channel = "custom" },
		func(i *serviceInventory) { i.Kind = "inno" },
		func(i *serviceInventory) {
			f := i.Files[4]
			f.Path = "plugins/test.dll/file"
			i.Files = append(i.Files, f)
		},
		func(i *serviceInventory) {
			f := i.Files[4]
			f.Path = "plugins/Test.dll"
			i.Files = append(i.Files[:4], f, i.Files[4])
		},
		func(i *serviceInventory) {
			f := i.Files[4]
			f.Path = "plugins"
			i.Files = append(i.Files[:4], f, i.Files[4])
		},
	} {
		inv, err := parseServiceInventory(e.Inventory, serviceTarget)
		if err != nil {
			t.Fatal(err)
		}
		change(&inv)
		raw, _ := json.Marshal(inv)
		if _, err := parseServiceInventory(raw, serviceTarget); err == nil {
			t.Fatal("accepted invalid installation inventory")
		}
	}
}
