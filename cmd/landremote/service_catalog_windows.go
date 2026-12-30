package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"landremote/internal/managedstate"
	"landremote/internal/manageipc"
	"landremote/internal/releasesig"
	"landremote/internal/winmanage"
	"landremote/internal/winupdate"
)

// The manager and its bound worker use machine policy only. The two build
// switches are independent release gates, both unset in development builds.
var officialRemoteUpdateBuild string

type machineUpdatePolicy struct {
	Schema   int    `json:"schema_version"`
	Silent   bool   `json:"allow_silent_official_update"`
	Remote   bool   `json:"allow_remote_update"`
	Revision uint64 `json:"revision,string"`
}

func readUpdatePolicy() (machineUpdatePolicy, error) {
	var p machineUpdatePolicy
	if !b2TrustAvailable() || winupdate.ServiceUpdateBuild != currentAppVersion() || winupdate.ReleasePublicKeys != defaultUpdatePublicKey {
		return p, winupdate.ErrServiceUnsupported
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, installKey+"\\Private", registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return p, managedstate.ErrRecovery
	}
	defer key.Close()
	if !protectedInstallKey(key, true) {
		return p, managedstate.ErrRecovery
	}
	if _, _, err = key.GetValue("UpdatePolicy", nil); errors.Is(err, registry.ErrNotExist) {
		return p, winupdate.ErrServiceUnsupported
	}
	if readAnchorValue(key, "UpdatePolicy", &p) != nil || p.Schema != 1 || p.Revision == 0 || p.Remote && !p.Silent {
		return machineUpdatePolicy{}, managedstate.ErrRecovery
	}
	return p, nil
}

func serviceRemoteAllowed() bool {
	if officialRemoteUpdateBuild != currentAppVersion() {
		return false
	}
	p, err := readUpdatePolicy()
	return err == nil && p.Silent && p.Remote
}

func serviceDisplayDir() string {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil || !filepath.IsAbs(base) {
		return ""
	}
	return filepath.Join(base, "LandRemoteService", "display")
}

type serviceRelease struct {
	candidate winupdate.ServiceCandidate
	evidence  winupdate.ServiceEvidence
	digest    string
	policy    machineUpdatePolicy
	source    updateConfig
	installer releaseAsset
	expires   time.Time
}

// A restricted HTTP client deliberately skips newAppUpdater, config readers,
// personal cache, proxy discovery and credential fallback.
func serviceDownloader(ctx context.Context) *appUpdater {
	httpClient := newUpdateClient(nil)
	transport := httpClient.Transport.(*http.Transport)
	transport.MaxResponseHeaderBytes = 64 << 10
	transport.DisableCompression = true
	return &appUpdater{ctx: ctx, apiBase: "https://api.github.com", client: httpClient, mirrorClient: httpClient,
		downloadOptions: downloadOptions{readTimeout: 30 * time.Second}}
}

func officialTransport(cfg updateConfig, asset releaseAsset) bool {
	// Construct GitHub asset requests only from positive IDs and the compiled
	// repo. Mirror URLs must pass the existing per-hop HTTPS/path validator.
	return cfg.Token == "" && cfg.MirrorURL == "" && cfg.Repo == "" &&
		(cfg.Source == "mirror" && officialMirror(cfg.effectiveMirrorURL()) ||
			cfg.Source == "github" && validUpdateRepo(cfg.effectiveRepo()) && asset.ID > 0)
}

func serviceAsset(ctx context.Context, u *appUpdater, cfg updateConfig, asset releaseAsset, limit int64) (*http.Response, error) {
	if !officialTransport(cfg, asset) || asset.Size <= 0 || asset.Size > limit {
		return nil, errUpdateSignature
	}
	res, err := u.asset(ctx, cfg, asset)
	if err != nil {
		return nil, err
	}
	if res.ContentLength >= 0 && res.ContentLength != asset.Size || res.Uncompressed {
		res.Body.Close()
		return nil, errUpdateSignature
	}
	return res, nil
}

func serviceDiscovery(ctx context.Context, u *appUpdater, policy machineUpdatePolicy) (*serviceRelease, error) {
	cfg := updateConfig{Source: "mirror"}
	if strings.TrimSpace(defaultUpdateMirror) == "" {
		cfg.Source = "github"
	}
	p, err := policyFor(cfg)
	if err != nil || !persistentAuthority(p) || p.TrustID == "" || !b2TrustAvailable() || !policy.Silent {
		return nil, winupdate.ErrServiceUnsupported
	}
	latest, err := u.latestForPolicy(ctx, cfg, p)
	if err != nil {
		return nil, err
	}
	status := initialUpdateStatus(cfg)
	var descriptor, inventory releaseAsset
	installer, sums, sig, err := describeReleaseAssets(&status, latest, true, &descriptor)
	if err != nil {
		return nil, err
	}
	if status.State == "up_to_date" {
		return nil, managedstate.ErrFloor
	}
	target := releasesig.CanonicalVersion(latest.Tag)
	if err = winupdate.CheckServiceUpgrade(currentAppVersion(), target); err != nil {
		return nil, err
	}
	for _, a := range latest.Assets {
		if !strings.HasPrefix(strings.ToLower(a.Name), "landremote-install-") {
			continue
		}
		if a.Name != winupdate.ServiceInventoryName(target) || inventory.Name != "" {
			return nil, errUpdateSignature
		}
		inventory = a
	}
	var e winupdate.ServiceEvidence
	for _, f := range []struct {
		asset releaseAsset
		limit int64
		dst   *[]byte
	}{
		{sums, releasesig.MaxB2SumsSize, &e.Sums}, {sig, 4096, &e.Signature}, {descriptor, releasesig.MaxB2DescriptorSize, &e.Descriptor}, {inventory, winupdate.MaxServiceInventorySize, &e.Inventory},
	} {
		res, err := serviceAsset(ctx, u, cfg, f.asset, f.limit)
		if err != nil {
			return nil, err
		}
		data, err := readUpdateData(res.Body, f.asset.Size)
		res.Body.Close()
		if err != nil || int64(len(data)) != f.asset.Size {
			return nil, errUpdateSignature
		}
		*f.dst = data
	}
	c, err := winupdate.VerifyServiceRelease(currentAppVersion(), target, e)
	if err != nil || c.Installer != installer.Name || c.Size != installer.Size || !officialTransport(cfg, installer) {
		return nil, errUpdateSignature
	}
	return &serviceRelease{candidate: c, evidence: e, digest: serviceBundleID(target, c.SumsSHA256, revisionOf(e.Signature)),
		policy: policy, source: cfg, installer: installer, expires: time.Now().Add(30 * time.Minute)}, nil
}

// Recompute on the replacement worker from a fresh protected generation.
// A public device label, old session ID or operation ID alone cannot select
// another user's receipt. A changed pairing or actual logon fails closed.
func remoteUpdateSubject(installation string, state managedstate.Snapshot, peer string, user winmanage.ConsoleUser) string {
	paired, _, _ := controllerCeiling(state, peer)
	p, h := state.Peers.Peers[peer], state.History.History[peer]
	if !paired || !manageipc.ValidID(installation) || !manageipc.ValidNonce(state.DeviceID) ||
		!manageipc.ValidNonce(peer) || state.DeviceID == peer || p.PubKey == "" || p.PairedAt <= 0 ||
		h.PairRevision == 0 || h.PairRevision > state.Peers.Revision || user.UserSID == "" || user.LogonSID == "" ||
		user.AuthID == 0 || user.SessionID == 0 || user.SessionID == winmanage.UnknownConsole || user.Locked || user.Switching {
		return ""
	}
	return updateDigest("b2-update-owner", installation, state.DeviceID, peer, p.PubKey, p.Role,
		strconv.FormatInt(p.PairedAt, 10), strconv.FormatUint(p.RevokedEpoch, 10), strconv.FormatUint(h.PairRevision, 10),
		user.UserSID, user.LogonSID, strconv.FormatUint(user.AuthID, 10), strconv.FormatUint(uint64(user.SessionID), 10))
}

func (op *serviceOperation) prepare() (*winupdate.ServiceUpgrade, error) {
	ctx, r, authorize := op.ctx, op.release, op.authorize
	if err := authorize(); err != nil {
		return nil, err
	}
	client := serviceDownloader(ctx)
	defer client.client.CloseIdleConnections()
	// Repeat discovery under the authenticated request. A changed catalog
	// invalidates the offer even if both installers have the same version.
	now, err := serviceDiscovery(ctx, client, r.policy)
	if err != nil || now.candidate != r.candidate || now.digest != r.digest {
		return nil, errUpdateSignature
	}
	if err = authorize(); err != nil {
		return nil, err
	}
	res, err := serviceAsset(ctx, client, now.source, now.installer, maxInstallerSize)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if op.owner == nil {
		w := op.manager.a.control
		subject := remoteUpdateSubject(w.writer.latest.Load().Current.InstallationID, w.state, op.grant.Peer, w.user)
		if subject == "" {
			return nil, manageipc.ErrAccessDenied
		}
		return winupdate.PrepareRemoteServiceUpgrade(ctx, currentAppVersion(), now.candidate.Version, now.evidence, res.Body, authorize, op.id, subject)
	}
	return winupdate.PrepareServiceUpgrade(ctx, currentAppVersion(), now.candidate.Version, now.evidence, res.Body, authorize, op.requestID)
}
