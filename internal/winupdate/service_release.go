package winupdate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
	"landremote/internal/rendezvous"
)

// ReleasePublicKeys is set at build time by the official packaging pipeline.
// Neither a caller-supplied digest nor the application's key list authorizes
// the privileged copy.
var ReleasePublicKeys string

// ServiceUpdateBuild is set to the canonical running version in *both* the
// manager and the helper only for releases qualified for supervised updates.
// A classic or older B2 build is not upgraded into a trust root at runtime.
var ServiceUpdateBuild string

var ErrServiceUnsupported = errors.New("当前服务不支持免 UAC 更新")
var errServiceRelease = errors.New("官方更新签名或安装清单校验失败")

const MaxServiceInventorySize = 8 << 20

// ServiceEvidence is fetched by the service, never decoded from an IPC
// request. The B2 descriptor binds the size, channel and layout. The third
// signed entry binds all installed files without widening legacy B2 parsing.
type ServiceEvidence struct {
	Sums, Signature, Descriptor, Inventory []byte
}

type ServiceCandidate struct {
	Version, Installer, SHA256, SumsSHA256, InventorySHA256, CandidateID string
	Size                                                                 int64
	SecurityCritical                                                     bool
}

func ServiceInventoryName(target string) string {
	return "LandRemote-Install-" + target + "-x64.json"
}

func stableParts(version string) ([3]uint16, error) {
	var parts [3]uint16
	if len(version) < 5 || len(version) > 17 || strings.Count(version, ".") != 2 {
		return parts, managedstate.ErrFloor
	}
	for i, part := range strings.Split(version, ".") {
		n, err := strconv.ParseUint(part, 10, 16)
		if err != nil || strconv.FormatUint(n, 10) != part {
			return parts, managedstate.ErrFloor
		}
		parts[i] = uint16(n)
	}
	return parts, nil
}

// CheckServiceUpgrade accepts canonical internal versions only. Normalize a
// single tag prefix at the release catalog boundary, never on the wire.
func CheckServiceUpgrade(running, target string) error {
	if _, err := stableParts(running); err != nil {
		return err
	}
	if _, err := stableParts(target); err != nil {
		return err
	}
	if n, err := rendezvous.CompareAppVersion(target, running); err != nil || n <= 0 {
		return managedstate.ErrFloor
	}
	return nil
}

type serviceInventory struct {
	Schema       int             `json:"schema_version"`
	Product      string          `json:"product"`
	Channel      string          `json:"channel"`
	Platform     string          `json:"platform"`
	Architecture string          `json:"architecture"`
	Version      string          `json:"version"`
	Kind         string          `json:"installer_kind"`
	SetupArch    string          `json:"installer_architecture"`
	Updater      int             `json:"min_updater"`
	Layout       int             `json:"layout_version"`
	Files        []inventoryFile `json:"files"`
}

type inventoryFile struct {
	Path    string  `json:"path"`
	Size    *uint64 `json:"size"`
	SHA256  string  `json:"sha256"`
	Role    string  `json:"role"`
	Version string  `json:"version,omitempty"`
}

func safeInventoryPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > 240 || strings.ContainsAny(name, "\\:*?\"<>|") {
		return false
	}
	for _, c := range name {
		if c < 32 || c > 126 {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		base, _, _ := strings.Cut(strings.ToUpper(part), ".")
		base = strings.TrimRight(base, " ")
		switch base {
		case "CON", "AUX", "NUL", "PRN", "CONIN$", "CONOUT$", "CLOCK$":
			return false
		}
		if len(base) == 4 && (base[:3] == "COM" || base[:3] == "LPT") && base[3] >= '1' && base[3] <= '9' {
			return false
		}
		if strings.TrimRight(part, " .") != part {
			return false
		}
	}
	return true
}

func parseServiceInventory(data []byte, target string) (serviceInventory, error) {
	var inv serviceInventory
	if len(data) > MaxServiceInventorySize || json.Unmarshal(data, &inv, json.RejectUnknownMembers(true)) != nil ||
		inv.Schema != 1 || inv.Product != "LandRemote" || inv.Channel != "stable" || inv.Version != target ||
		inv.Platform != "windows" || inv.Architecture != "amd64" || inv.Kind != "inno-service-v1" ||
		inv.SetupArch != "x86" || inv.Updater != 1 || inv.Layout != 1 || len(inv.Files) > 16384 {
		return serviceInventory{}, errServiceRelease
	}
	// The B2 manager is a separate executable in the installed layout.
	required := map[string]string{
		"landremote.exe": "backend", "landremote-service.exe": "backend",
		"landremote-update.exe": "update_helper", "landremote-qt.exe": "qt_frontend",
	}
	paths := make(map[string]bool, len(inv.Files))
	prev := ""
	for _, f := range inv.Files {
		if f.Path <= prev || !safeInventoryPath(f.Path) || !validHex(f.SHA256, 32) || f.Size == nil || *f.Size > releasesig.MaxB2InstallerSize {
			return serviceInventory{}, errServiceRelease
		}
		prev = f.Path
		name := strings.ToLower(f.Path)
		if _, exists := paths[name]; exists {
			return serviceInventory{}, errServiceRelease
		}
		paths[name] = true
		for i := range name {
			if name[i] != '/' {
				continue
			}
			if paths[name[:i]] {
				return serviceInventory{}, errServiceRelease
			}
			paths[name[:i]] = false
		}
		if role, ok := required[f.Path]; ok {
			if role != f.Role || f.Version != target || *f.Size == 0 {
				return serviceInventory{}, errServiceRelease
			}
			delete(required, f.Path)
		} else {
			switch f.Role {
			case "runtime", "plugin", "qml", "resource", "license":
			default:
				return serviceInventory{}, errServiceRelease
			}
		}
	}
	if len(required) != 0 {
		return serviceInventory{}, errServiceRelease
	}
	return inv, nil
}

func serviceDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Only this correlation digest is public. The private executor operation ID
// and the desktop transaction ID are distinct and never select each other.
func serviceReceipt(installation, desktop, target, sums, signature string) string {
	return serviceDigest([]byte(strings.Join([]string{"LandRemote.service-result.v1", installation, desktop, target, sums, signature}, "|")))
}

// VerifyServiceBundle extends the B2 release manifest for clients that
// haven't fetched the inventory. This is not sufficient to authorize Setup.
func VerifyServiceBundle(keys []ed25519.PublicKey, tag string, sums, sig, descriptor []byte) (releasesig.B2Release, error) {
	d, _, _, err := verifyServiceBundle(keys, strings.TrimPrefix(tag, "v"), ServiceEvidence{Sums: sums, Signature: sig, Descriptor: descriptor})
	return d, err
}

func verifyServiceBundle(keys []ed25519.PublicKey, target string, e ServiceEvidence) (releasesig.B2Release, releasesig.VerifiedManifest, string, error) {
	var empty releasesig.B2Release
	var blank releasesig.VerifiedManifest
	if _, err := stableParts(target); err != nil || len(e.Sums) > releasesig.MaxB2SumsSize || len(e.Signature) > releasesig.MaxSignatureFileSize ||
		len(e.Descriptor) > releasesig.MaxB2DescriptorSize {
		return empty, blank, "", errServiceRelease
	}
	signed, err := releasesig.VerifyManifest(keys, target, e.Sums, e.Signature)
	if err != nil || signed.Format != releasesig.FormatV2 {
		return empty, blank, "", errServiceRelease
	}
	var d releasesig.B2Release
	if json.Unmarshal(e.Descriptor, &d, json.RejectUnknownMembers(true)) != nil ||
		d.Schema != 1 || d.Product != "LandRemote" || d.Channel != "official" || d.Version != target ||
		d.Platform != "windows/amd64" || d.Layout != managedstate.LayoutVersion || d.MinimumReader != managedstate.MinimumReader ||
		d.Installer != releasesig.B2InstallerName(target) || !validHex(d.SHA256, 32) || d.Size <= 0 || d.Size > releasesig.MaxB2InstallerSize {
		return empty, blank, "", errServiceRelease
	}
	prefix := fmt.Sprintf("%s  %s\n%s  %s\n", serviceDigest(e.Descriptor), releasesig.B2DescriptorName(target), d.SHA256, d.Installer)
	tail, ok := bytes.CutPrefix(e.Sums, []byte(prefix))
	if !ok {
		return empty, blank, "", errServiceRelease
	}
	digest, ok := strings.CutSuffix(string(tail), "  "+ServiceInventoryName(target)+"\n")
	if !ok || !validHex(digest, 32) {
		return empty, blank, "", errServiceRelease
	}
	return d, signed, digest, nil
}

// VerifyServiceRelease uses the same compiled trust set and V2 signing
// payload as the administrator path. It has no checksum-only or V1 mode.
func VerifyServiceRelease(running, target string, e ServiceEvidence) (ServiceCandidate, error) {
	var c ServiceCandidate
	if err := CheckServiceUpgrade(running, target); err != nil {
		return c, err
	}
	keys, err := releasesig.ParsePublicKeys(ReleasePublicKeys)
	if err != nil {
		return c, ErrServiceUnsupported
	}
	d, signed, inventoryDigest, err := verifyServiceBundle(keys, target, e)
	if err != nil || len(e.Inventory) > MaxServiceInventorySize || serviceDigest(e.Inventory) != inventoryDigest {
		return c, errServiceRelease
	}
	inv, err := parseServiceInventory(e.Inventory, target)
	if err != nil {
		return c, err
	}
	id := []byte("landremote-update-candidate-v1")
	for _, s := range []string{inv.Product, inv.Channel, inv.Platform, inv.Architecture, target, inv.Kind, d.Installer, signed.KeyID} {
		id = binary.BigEndian.AppendUint32(id, uint32(len(s)))
		id = append(id, s...)
	}
	id = binary.BigEndian.AppendUint64(id, uint64(d.Size))
	for _, digest := range []string{d.SHA256, inventoryDigest, signed.SumsSHA256} {
		id, err = hex.AppendDecode(id, []byte(digest))
		if err != nil {
			return c, errServiceRelease
		}
	}
	id = binary.BigEndian.AppendUint16(id, uint16(inv.Updater))
	id = append(id, 0)
	if signed.SecurityCritical {
		id[len(id)-1] = 1
	}
	return ServiceCandidate{Version: target, Installer: d.Installer, SHA256: d.SHA256, SumsSHA256: signed.SumsSHA256,
		InventorySHA256: inventoryDigest, CandidateID: serviceDigest(id), Size: d.Size, SecurityCritical: signed.SecurityCritical}, nil
}
