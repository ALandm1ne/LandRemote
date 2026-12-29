package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"landremote/internal/rendezvous"
)

var (
	errMissingSignal      = errors.New("missing signaling URL; pass --signal or configure a profile")
	errSignalSecret       = errors.New("无法读取或保存信令令牌，请重新输入")
	errSignalConfig       = errors.New("信令配置无效或无法读取，请检查配置文件")
	errSignalDraft        = errors.New("请检查配置名称、地址、证书指纹及网络规则")
	errBuiltinDestination = errors.New("内置默认信令的地址和证书随版本更新。请为自定义地址输入新令牌，或新增自建信令配置。")
)

func bindSignalAliases(f *flag.FlagSet, url, pin, file *string) {
	f.StringVar(url, "signal-url", "", "signaling WSS URL")
	f.StringVar(pin, "signal-cert-pin", "", "TLS certificate pin")
	f.StringVar(file, "signal-token-file", "", "enrollment token file")
}

func signalSecretPath(dir, ref string) (string, error) {
	if len(ref) != 64 {
		return "", errSignalSecret
	}
	if _, err := hex.DecodeString(ref); err != nil || strings.ToLower(ref) != ref {
		return "", errSignalSecret
	}
	if dir == "" {
		dir = rendezvous.DefaultStateDir
	}
	root := filepath.Join(dir, "signal-secrets")
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", errSignalSecret
		}
		// Isolate test state. Namespace portable installations by state directory.
		if rel, e := filepath.Rel(os.TempDir(), abs); e != nil || !filepath.IsLocal(rel) {
			key := sha256.Sum256([]byte(strings.ToLower(abs)))
			root = filepath.Join(local, "LandRemote", "signal-secrets", hex.EncodeToString(key[:]))
		}
	}
	return filepath.Join(root, ref), nil
}

// Bind the protected value as well as the editor's reuse decision. A
// manually redirected local profile cannot replay an old opaque reference.
func signalBinding(p rendezvous.SignalProfile) [32]byte {
	return sha256.Sum256([]byte(strings.Join([]string{p.ID, p.Mode, p.URL, p.TLSPolicy, p.CertPinSHA256}, "\x00")))
}

func storeSignalToken(dir string, p rendezvous.SignalProfile, token string) (string, error) {
	return storeBoundSecret(dir, signalBinding(p), strings.TrimSpace(token))
}

func iceBinding(id string, s rendezvous.ICEServerSpec) [32]byte {
	fields := append([]string{"turn-v1", id, s.Username}, s.URLs...)
	return sha256.Sum256([]byte(strings.Join(fields, "\x00")))
}

func storeBoundSecret(dir string, binding [32]byte, token string) (string, error) {
	f, _, err := standaloneSignalStore(dir).lock(context.Background())
	if err != nil {
		return "", errSignalSecret
	}
	defer f.Close()
	if strings.TrimSpace(token) == "" {
		return "", errSignalSecret
	}
	return createV1Credential(f, binding, token)
}

func retiredSignalRef(ref string) string {
	return signalDigest([]byte("LandRemote/signaling/retired-v1/" + ref))
}

func readSignalToken(dir string, p rendezvous.SignalProfile) (string, error) {
	return readV1Secret(dir, p.TokenRef, signalBinding(p), false)
}

func readBoundSecret(dir, ref string, binding [32]byte) (string, error) {
	// A running V1 TURN candidate set can outlive the editor revision.
	return readV1Secret(dir, ref, binding, true)
}

func readV1Secret(dir, ref string, binding [32]byte, allowRetired bool) (string, error) {
	path, err := signalSecretPath(dir, ref)
	if err != nil {
		return "", errSignalSecret
	}
	data, err := readStandaloneSignalFile(filepath.Dir(path), ref, signalSecretMax)
	if allowRetired && errors.Is(err, os.ErrNotExist) {
		data, err = readStandaloneSignalFile(filepath.Dir(path), retiredSignalRef(ref), signalSecretMax)
	}
	if err != nil {
		return "", errSignalSecret
	}
	defer clear(data)
	raw, err := protectSignalSecret(data, true)
	defer clear(raw)
	if err != nil || len(raw) <= len(binding) || !bytes.HasPrefix(raw, binding[:]) {
		return "", errSignalSecret
	}
	return string(raw[len(binding):]), nil
}

func readEnrollmentFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", errSignalSecret
	}
	defer clear(raw)
	return strings.TrimSpace(string(raw)), nil
}

func findSignal(cfg rendezvous.ProfileConfig, id string) rendezvous.SignalProfile {
	for _, p := range cfg.Profiles {
		if p.ID == id {
			return p
		}
	}
	return rendezvous.SignalProfile{}
}

func sameSignalDestination(a, b rendezvous.SignalProfile) bool {
	return a.ID == b.ID && a.Mode == rendezvous.ModeSignalServer && a.Mode == b.Mode &&
		a.URL == b.URL && a.TLSPolicy == b.TLSPolicy && a.CertPinSHA256 == b.CertPinSHA256
}

func loadEffectiveProfiles(dir string) (rendezvous.ProfileConfig, error) {
	cfg, err := rendezvous.NewProfileStore(dir).Load()
	if err != nil {
		return rendezvous.ProfileConfig{}, errSignalConfig
	}
	return reconcileBuiltinProfile(cfg), nil
}

func resolveSignalSettings(dir, flagURL, flagPin, flagFile string) (string, string, string, error) {
	cfg, err := pairServerConfig(dir, flagURL, flagPin, flagFile)
	return cfg.URL, cfg.CertPin, cfg.Token, err
}

// Keep credentials and interface approval tied to the same snapshot.
func pairServerConfig(dir, flagURL, flagPin, flagFile string) (rendezvous.ClientConfig, error) {
	snap, err := rendezvous.NewProfileStore(dir).LoadSnapshot()
	if err != nil {
		return rendezvous.ClientConfig{}, errSignalConfig
	}
	if snap.State == rendezvous.ConfigStateDisabled {
		return rendezvous.ClientConfig{}, errMissingSignal
	}
	if snap.State == rendezvous.ConfigStateAbsent || snap.State == rendezvous.ConfigStateConfigured && snap.V1.Version == 1 {
		cfg := reconcileBuiltinProfile(snap.V1)
		url, pin, token, err := resolveProfileSettings(cfg, dir, flagURL, flagPin, flagFile)
		if err != nil {
			return rendezvous.ClientConfig{}, err
		}
		p := peerProfile(cfg, "")
		p.URL, p.CertPinSHA256 = url, pin
		return serverConfig(nil, p, token), nil
	}
	if snap.State != rendezvous.ConfigStateConfigured {
		return rendezvous.ClientConfig{}, errSignalConfig
	}
	ctx := context.Background()
	active, err := standaloneSignalStore(dir).startRuntime(ctx)
	if err != nil {
		return rendezvous.ClientConfig{}, errSignalConfig
	}
	defer active.release()
	cfg, err := overrideSignalV2(effectiveSignalV2(active.V2.ProfileConfigV2), flagURL, flagPin, strings.TrimSpace(flagFile) != "")
	if err != nil {
		return rendezvous.ClientConfig{}, errSignalConfig
	}
	p, ok := simpleSignalServer(cfg, cfg.DefaultProfileID)
	if !ok {
		return rendezvous.ClientConfig{}, errMissingSignal
	}
	var token string
	if path := strings.TrimSpace(flagFile); path != "" {
		token, err = readEnrollmentFile(path)
	} else {
		token, err = active.token(ctx, p)
	}
	if err != nil {
		return rendezvous.ClientConfig{}, errSignalSecret
	}
	return singleServerConfig(nil, p, token), nil
}

// The single-server transport cannot enforce media adapter filters,
// TURN policy or multi-route budgets. Reject any unsupported plan.
func singleSignalRoute(cfg rendezvous.ProfileConfigV2, peer string) (rendezvous.SignalProfileV2, bool) {
	plan, err := rendezvous.ResolveRoutePlan(cfg, peer)
	if err != nil || len(plan.Routes) != 1 || plan.Routes[0].Kind != rendezvous.PathSignalServer || plan.Routes[0].DialTimeoutMS != 0 || plan.TotalTimeoutMS != 6000 {
		return rendezvous.SignalProfileV2{}, false
	}
	return simpleSignalServer(cfg, plan.Routes[0].ProfileID)
}

func simpleSignalServer(cfg rendezvous.ProfileConfigV2, id string) (rendezvous.SignalProfileV2, bool) {
	physical := rendezvous.EgressPolicyV2{Class: rendezvous.EgressPhysical}
	for _, p := range cfg.Profiles {
		if p.ID == id && p.Mode == rendezvous.ModeSignalServer && reflect.DeepEqual(p.MediaEgress, physical) && len(p.ICEServers) == 0 && len(p.MediaPublish) == 0 {
			return p, true
		}
	}
	return rendezvous.SignalProfileV2{}, false
}

func resolveProfileSettings(cfg rendezvous.ProfileConfig, dir, flagURL, flagPin, flagFile string) (string, string, string, error) {
	var err error
	url, pin, file := strings.TrimSpace(flagURL), strings.TrimSpace(flagPin), strings.TrimSpace(flagFile)
	var token string
	if len(cfg.Profiles) == 0 {
		legacy, e := rendezvous.LoadSignalConfig(dir)
		if e != nil {
			return "", "", "", errSignalConfig
		}
		baseline := strings.TrimSpace(legacy.URL)
		if baseline == "" {
			baseline = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL"))
		}
		if url == "" {
			url = baseline
		}
		// With no stored or environment URL, the explicit URL is the
		// original V1 target for the process's enrollment environment.
		changedTarget := baseline != "" && strings.TrimSpace(flagURL) != "" && url != baseline
		if pin == "" && !changedTarget {
			pin = strings.TrimSpace(legacy.CertPin)
		}
		if pin == "" && (!changedTarget || legacy.URL != "") {
			pin = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_PIN"))
		}
		if file == "" && !changedTarget {
			file = strings.TrimSpace(legacy.TokenFile)
		}
		token = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_TOKEN"))
		// An explicit destination override must not forward a saved file.
		if changedTarget && file == "" {
			token = ""
		}
		if url == "" {
			if bp, btok, ok := builtinDefaultSignalProfile(); ok {
				url = bp.URL
				if pin == "" {
					pin = bp.CertPinSHA256
				}
				if file == "" && token == "" && pin == bp.CertPinSHA256 {
					token = btok
				}
			} else {
				return "", "", "", errMissingSignal
			}
		}
	} else {
		p := findSignal(cfg, cfg.DefaultProfileID)
		if url == "" {
			if p.Mode != rendezvous.ModeSignalServer {
				return "", "", "", nil
			}
			url = p.URL
		}
		if url == p.URL {
			if pin == "" {
				pin = p.CertPinSHA256
			}
			if file == "" && pin == p.CertPinSHA256 {
				if p.TokenRef != "" {
					token, err = readSignalToken(dir, p)
				} else if btok, ok := builtinTokenFor(p); ok {
					token = btok
				}
			}
			if file == "" && p.TokenRequired && token == "" {
				return "", "", "", errSignalSecret
			}
		}
	}
	if file != "" {
		token, err = readEnrollmentFile(file)
	}
	if err != nil {
		return "", "", "", errSignalSecret
	}
	return url, pin, token, nil
}

type signalSettings struct {
	cfg              rendezvous.ProfileConfig
	v2               *rendezvous.ProfileConfigV2
	source, revision string
	legacyFile       string
	builtinToken     string
}

func loadSignalSettings(dir string) (signalSettings, error) {
	snap, err := rendezvous.NewProfileStore(dir).LoadSnapshot()
	if err != nil {
		return signalSettings{}, errSignalConfig
	}
	if snap.V2.Version == 2 {
		// The V1 desktop editor cannot represent V2 permissions. Omit its
		// write revision while allowing a strictly redacted bundle export.
		v := snap.V2
		owner, e := standaloneSignalStore(dir).subject()
		if e != nil || !signalOwnerMatches(v, owner) {
			return signalSettings{}, errSignalConfig
		}
		return signalSettings{source: "profiles-v2", v2: &v.ProfileConfigV2}, nil
	}
	cfg := reconcileBuiltinProfile(snap.V1)
	if snap.State == rendezvous.ConfigStateAbsent {
		cfg = rendezvous.ProfileConfig{Version: 1, Profiles: []rendezvous.SignalProfile{}}
	}
	s := signalSettings{cfg: cfg, source: "profiles"}
	if snap.State == rendezvous.ConfigStateAbsent {
		s.source = "none"
		legacy, err := rendezvous.LoadSignalConfig(dir)
		if err != nil {
			return signalSettings{}, errSignalConfig
		}
		if legacy.URL != "" {
			p := rendezvous.SignalProfile{ID: "legacy", Name: "原有信令服务器", Mode: rendezvous.ModeSignalServer,
				URL: strings.TrimSpace(legacy.URL), TLSPolicy: rendezvous.TLSSystemCA, CertPinSHA256: strings.TrimSpace(legacy.CertPin), TokenRequired: legacy.TokenFile != ""}
			if p.CertPinSHA256 != "" {
				p.TLSPolicy = rendezvous.TLSPinnedCert
			}
			s.cfg.DefaultProfileID = p.ID
			s.cfg.Profiles = []rendezvous.SignalProfile{p}
			raw, _ := json.Marshal(s.cfg)
			if _, _, err := rendezvous.DecodeBundle(raw); err != nil {
				return signalSettings{}, errSignalConfig
			}
			s.source = "legacy"
			s.legacyFile = legacy.TokenFile
		} else if bp, btok, ok := builtinDefaultSignalProfile(); ok {
			s.cfg.DefaultProfileID = bp.ID
			s.cfg.Profiles = []rendezvous.SignalProfile{bp}
			s.source = "builtin"
			s.builtinToken = btok
		}
	}
	// Include local references in the opaque revision, never in public JSON.
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(s.cfg)
	_ = enc.Encode(s.source)
	_ = enc.Encode(s.legacyFile)
	_ = enc.Encode(s.builtinToken != "")
	for _, p := range cfg.Profiles {
		_ = enc.Encode(p.TokenRef)
		for _, s := range p.ICEServers {
			_ = enc.Encode(s.CredentialRef)
		}
	}
	s.revision = fmt.Sprintf("%x", h.Sum(nil))
	return s, nil
}

func (s signalSettings) token(dir string, p rendezvous.SignalProfile) (string, error) {
	if s.source == "legacy" && s.legacyFile != "" {
		return readEnrollmentFile(s.legacyFile)
	}
	if s.source == "builtin" && s.builtinToken != "" {
		if bp, btok, ok := builtinDefaultSignalProfile(); ok && sameSignalDestination(bp, p) {
			return btok, nil
		}
	}
	if p.TokenRef != "" {
		return readSignalToken(dir, p)
	}
	if btok, ok := builtinTokenFor(p); ok {
		return btok, nil
	}
	return "", nil
}

func (b *desktopBridge) signalOwnership() (string, string) {
	if !standaloneSignalOwner() {
		return "service-managed", "当前信令由 LandRemoteService 管理。请通过服务管理界面修改。"
	}
	// desktopWorker uses matchingWorker, including canonical state directory
	// comparison. A running service for a different directory has no authority.
	if b.worker != nil || desktopWorker(b.dir) != nil {
		return "service-managed", ""
	}
	if b.model == nil && b.residentActive != nil {
		return "external-resident", "另一驻留实例正在管理此配置。请在该实例中修改，仍可在此自检与导出。"
	}
	return "user", ""
}

type iceCredentialEdit struct {
	Credential string `json:"credential"`
	Clear      bool   `json:"clear"`
}

type signalTokenEdit struct {
	Token string `json:"token"`
	Clear bool   `json:"clear"`
}

// Write new immutable secrets first, publish references with one atomic
// replacement, then retire only credentials that are no longer referenced.
func (b *desktopBridge) saveSignal(req signalRequest) (signalSettings, error) {
	files, _, err := standaloneSignalStore(b.dir).lock(context.Background())
	if err != nil {
		return signalSettings{}, errSignalConfig
	}
	defer files.Close()
	if j, e := readSignalJournal(files); e != nil || j != nil {
		return signalSettings{}, errSignalRecovery
	}
	old, err := loadSignalSettings(b.dir)
	if err != nil {
		return old, err
	}
	if _, notice := b.signalOwnership(); notice != "" {
		return old, errors.New(notice)
	}
	if old.revision == "" || req.Revision != old.revision {
		return old, errors.New("配置已更改，请重新打开设置后再保存")
	}
	cfg, _, err := rendezvous.DecodeBundle(req.Bundle)
	if err != nil {
		return old, errSignalDraft
	}
	if err := validateDirectTLSListeners(b.dir, cfg); err != nil {
		return old, err
	}
	for id, e := range req.Tokens {
		if findSignal(cfg, id).Mode != rendezvous.ModeSignalServer || e.Clear && e.Token != "" || len(e.Token) > 4096 {
			return old, errSignalDraft
		}
	}
	for id, edits := range req.ICECredentials {
		p := findSignal(cfg, id)
		if p.ID == "" {
			return old, errSignalDraft
		}
		for j, e := range edits {
			if j < 0 || j >= len(p.ICEServers) || !p.ICEServers[j].TURN() {
				return old, errSignalDraft
			}
			if e.Clear && e.Credential != "" || !e.Clear && (e.Credential == "" || len(e.Credential) > 4096 || p.ICEServers[j].Username == "") {
				return old, errSignalDraft
			}
		}
	}
	var created []string
	defer func() {
		if len(created) == 0 {
			return
		}
		if _, err := files.Secrets(); err == nil {
			for _, ref := range created {
				_ = files.RemoveSecret(ref)
			}
		}
	}()
	keep := map[string]bool{}
	for i, p := range cfg.Profiles {
		prev := findSignal(old.cfg, p.ID)
		for j := range p.ICEServers {
			server := &p.ICEServers[j]
			if !server.TURN() {
				continue
			}
			edit := req.ICECredentials[p.ID][j]
			binding := iceBinding(p.ID, *server)
			switch {
			case edit.Clear:
				server.CredentialRequired = false
			case edit.Credential != "":
				ref, err := createV1Credential(files, binding, edit.Credential)
				if err != nil {
					return old, errors.New("无法保存 TURN 密码，请重新输入")
				}
				created = append(created, ref)
				server.CredentialRef = ref
				server.CredentialRequired = true
			default:
				for _, saved := range prev.ICEServers {
					if iceBinding(p.ID, saved) == binding && saved.CredentialRef != "" {
						server.CredentialRef = saved.CredentialRef
						break
					}
				}
			}
			keep[server.CredentialRef] = true
		}
		e := req.Tokens[p.ID]
		if e.Clear || p.Mode != rendezvous.ModeSignalServer {
			if e.Clear && p.ID == builtinSignalProfileID {
				cfg.Profiles[i].TokenRequired = false
			}
			continue
		}
		if e.Token == "" && sameSignalDestination(prev, p) {
			cfg.Profiles[i].TokenRef = prev.TokenRef
			if old.source == "builtin" {
				// Keep the built-in token out of user-scoped DPAPI so LocalSystem stays online.
				cfg.Profiles[i].TokenRequired = prev.TokenRequired
				continue
			}
			if old.legacyFile != "" {
				e.Token, err = old.token(b.dir, prev)
				if err != nil {
					return old, err
				}
			}
		}
		if e.Token != "" {
			ref, err := createV1Credential(files, signalBinding(p), strings.TrimSpace(e.Token))
			if err != nil {
				return old, err
			}
			created = append(created, ref)
			cfg.Profiles[i].TokenRef = ref
		}
		keep[cfg.Profiles[i].TokenRef] = true
	}
	// Do not silently discard destination edits on the next reconciliation.
	if bp, _, ok := builtinDefaultSignalProfile(); ok {
		p := findSignal(cfg, builtinSignalProfileID)
		if p.Mode == rendezvous.ModeSignalServer && p.TokenRef == "" && !sameSignalDestination(bp, p) {
			return old, errBuiltinDestination
		}
	}
	// Recheck after potentially slow DPAPI or legacy-file I/O.
	current, err := loadSignalSettings(b.dir)
	if err != nil {
		return old, err
	}
	if current.revision != old.revision {
		return old, errors.New("配置已更改，请重新打开设置后再保存")
	}
	if _, notice := b.signalOwnership(); notice != "" {
		return old, errors.New(notice)
	}
	data, err := rendezvous.EncodeProfileV1(cfg)
	if err != nil {
		return old, errSignalDraft
	}
	// Publish may fail readback after the rename. Leave uncertain refs to GC.
	created = nil
	if files.Publish(signalCurrent, data, true) != nil {
		return old, errors.New("无法保存信令配置，请检查写入权限")
	}
	clearWorkerStartupError(b.dir)

	// The original V1 editor revokes removed references. After a V2 hop,
	// the rollback set and live leases take precedence even on downgrade.
	if _, e := files.Read(signalDowngrade, signalMaxBytes); !errors.Is(e, os.ErrNotExist) || !files.NoRuntime() {
		return loadSignalSettings(b.dir)
	}
	for _, p := range old.cfg.Profiles {
		for _, server := range p.ICEServers {
			if ref := server.CredentialRef; ref != "" && !keep[ref] {
				_ = files.RetireSecret(ref, retiredSignalRef(ref))
			}
		}
		if p.TokenRef != "" && !keep[p.TokenRef] {
			_ = files.RetireSecret(p.TokenRef, retiredSignalRef(p.TokenRef))
		}
	}
	return loadSignalSettings(b.dir)
}

func removeSignalPeerPolicies(dir string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	return pruneSignalPeerPolicies(dir, ids)
}

func clearAllSignalPeerPolicies(dir string) error {
	return pruneSignalPeerPolicies(dir, nil)
}

func pruneSignalPeerPolicies(dir string, ids []string) error {
	ctx := context.Background()
	store := standaloneSignalStore(dir)
	files, owner, err := store.lock(ctx)
	if err != nil {
		return err
	}
	defer files.Close()
	if j, e := readSignalJournal(files); e != nil || j != nil {
		return errSignalRecovery
	}
	disk, err := readSignalDisk(files, signalCurrent, owner)
	if err != nil || disk.State != rendezvous.ConfigStateConfigured {
		return err
	}
	var data []byte
	if disk.V2.Version == 2 {
		if !prunePeerPolicies(disk.V2.PeerPolicies, ids) {
			return nil
		}
		data, err = rendezvous.EncodeLocalProfileV2(disk.V2)
		if err != nil {
			return err
		}
		_, err = store.publish(ctx, files, owner, disk, data, nil)
		return err
	}
	if !prunePeerPolicies(disk.V1.PeerPolicies, ids) {
		return nil
	}
	data, err = rendezvous.EncodeProfileV1(disk.V1)
	if err != nil {
		return err
	}
	return files.Publish(signalCurrent, data, true)
}

func prunePeerPolicies[T any](policies map[string]T, ids []string) bool {
	before := len(policies)
	if ids == nil {
		clear(policies)
	}
	for _, id := range ids {
		delete(policies, strings.ToLower(strings.TrimSpace(id)))
	}
	return len(policies) != before
}

// DPAPI is scoped to the effective principal. In addition to that envelope,
// bind each new secret to the deployment, target and purpose.
func canonicalSignalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Host = strings.ToLower(u.Host)
	if u.Port() == "443" {
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func canonicalTURN(s rendezvous.ICEServerSpec) []string {
	urls := slices.Clone(s.URLs)
	for i, raw := range urls {
		scheme, rest, _ := strings.Cut(raw, ":")
		authority, q, _ := strings.Cut(rest, "?")
		host, port, err := net.SplitHostPort(authority)
		if err != nil {
			host = strings.Trim(authority, "[]")
			port = "3478"
			if scheme == "turns" {
				port = "5349"
			}
		}
		if q == "" {
			q = "transport=udp"
			if scheme == "turns" {
				q = "transport=tcp"
			}
		}
		urls[i] = scheme + ":" + net.JoinHostPort(strings.ToLower(host), port) + "?" + q
	}
	slices.Sort(urls)
	return urls
}

func canonicalSignalBinding(owner string, p rendezvous.SignalProfileV2, turn *rendezvous.ICEServerSpec) [32]byte {
	pin, _ := rendezvous.NormalizePin(p.CertPinSHA256)
	fields := []string{rendezvous.BindingVersionV2Canonical, owner, p.ID, p.Mode, canonicalSignalURL(p.URL), p.TLSPolicy, hex.EncodeToString(pin[:])}
	if turn == nil {
		fields = append(fields, "wss")
	} else {
		fields = append(fields, "turn", turn.Username)
		fields = append(fields, canonicalTURN(*turn)...)
	}
	data, _ := json.Marshal(fields)
	return sha256.Sum256(data)
}

func signalBindingV2(owner string, p rendezvous.SignalProfileV2) [32]byte {
	if p.TokenBindingVer == rendezvous.BindingVersionV1Raw {
		return signalBinding(signalDestinationV1(p))
	}
	return canonicalSignalBinding(owner, p, nil)
}

func iceBindingV2(owner string, p rendezvous.SignalProfileV2, s rendezvous.ICEServerSpec) [32]byte {
	if s.CredentialBindingVer == rendezvous.BindingVersionV1Raw {
		return iceBinding(p.ID, s)
	}
	return canonicalSignalBinding(owner, p, &s)
}

// Only the shared V1 editor serves both the interactive user and the
// pre-B2 LocalSystem service. V2 keeps principal-scoped protection.
func createV1Credential(f signalFiles, binding [32]byte, value string) (string, error) {
	return writeSignalCredential(f, binding, value, protectMachineSignalSecret)
}

func createSignalCredential(f signalFiles, binding [32]byte, value string) (string, error) {
	return writeSignalCredential(f, binding, value, func(raw []byte) ([]byte, error) {
		return protectSignalSecret(raw, false)
	})
}

func writeSignalCredential(f signalFiles, binding [32]byte, value string, protect func([]byte) ([]byte, error)) (string, error) {
	if len(value) == 0 || len(value) > 4096 {
		return "", errSignalSecret
	}
	ref, err := rendezvous.RandomHex(32)
	if err != nil {
		return "", errSignalSecret
	}
	raw := append(binding[:], value...)
	defer clear(raw)
	data, err := protect(raw)
	defer clear(data)
	if err != nil || f.CreateSecret(ref, data) != nil {
		return "", errSignalSecret
	}
	return ref, nil
}

func decryptSignalCredential(f signalFiles, ref string, binding [32]byte) ([]byte, error) {
	data, err := f.ReadSecret(ref, signalSecretMax)
	if err != nil {
		return nil, errSignalSecret
	}
	defer clear(data)
	raw, err := protectSignalSecret(data, true)
	if err != nil || len(raw) <= len(binding) || !bytes.HasPrefix(raw, binding[:]) {
		clear(raw)
		return nil, errSignalSecret
	}
	return raw[len(binding):], nil
}

// Reuse comes exclusively from the current protected snapshot. For a raw
// binding preserve the exact old spelling and ordering on equivalent edits.
func prepareSignalCredentials(f signalFiles, owner string, prior rendezvous.LocalProfileV2, next *rendezvous.LocalProfileV2, req signalCommit) ([]string, error) {
	profiles := make(map[string]rendezvous.SignalProfileV2)
	for _, p := range next.Profiles {
		profiles[p.ID] = p
	}
	for id, e := range req.Tokens {
		if profiles[id].Mode != rendezvous.ModeSignalServer || e.Clear && e.Token != "" || len(e.Token) > 4096 {
			return nil, errSignalDraft
		}
	}
	for id, edits := range req.ICECredentials {
		p, ok := profiles[id]
		if !ok {
			return nil, errSignalDraft
		}
		for j, e := range edits {
			if j < 0 || j >= len(p.ICEServers) || !p.ICEServers[j].TURN() || e.Clear && e.Credential != "" || !e.Clear && (e.Credential == "" || len(e.Credential) > 4096 || p.ICEServers[j].Username == "") {
				return nil, errSignalDraft
			}
		}
	}
	previous := make(map[string]rendezvous.SignalProfileV2)
	for _, p := range prior.Profiles {
		previous[p.ID] = p
	}
	var created []string
	for i := range next.Profiles {
		p := &next.Profiles[i]
		old := previous[p.ID]
		e := req.Tokens[p.ID]
		switch {
		case e.Clear:
			p.TokenRequired = false
		case e.Token != "":
			ref, err := createSignalCredential(f, canonicalSignalBinding(owner, *p, nil), strings.TrimSpace(e.Token))
			if err != nil {
				return nil, err
			}
			p.TokenRef, p.TokenBindingVer, p.TokenRequired = ref, rendezvous.BindingVersionV2Canonical, true
			created = append(created, ref)
		case old.TokenRef != "" && canonicalSignalBinding(owner, old, nil) == canonicalSignalBinding(owner, *p, nil):
			p.TokenRef, p.TokenBindingVer = old.TokenRef, old.TokenBindingVer
			if p.TokenBindingVer == rendezvous.BindingVersionV1Raw {
				p.URL, p.CertPinSHA256 = old.URL, old.CertPinSHA256
			}
		}
		if p.ID == builtinSignalProfileID && p.Mode == rendezvous.ModeSignalServer && p.TokenRef == "" {
			if bp, _, ok := builtinDefaultSignalProfile(); ok && !sameSignalDestination(bp, signalDestinationV1(*p)) {
				return nil, errBuiltinDestination
			}
		}
		for j := range p.ICEServers {
			server := &p.ICEServers[j]
			edit := req.ICECredentials[p.ID][j]
			if !server.TURN() {
				continue
			}
			switch {
			case edit.Clear:
				server.CredentialRequired = false
			case edit.Credential != "":
				ref, err := createSignalCredential(f, canonicalSignalBinding(owner, *p, server), edit.Credential)
				if err != nil {
					return nil, err
				}
				server.CredentialRef, server.CredentialBindingVer, server.CredentialRequired = ref, rendezvous.BindingVersionV2Canonical, true
				created = append(created, ref)
			default:
				for _, saved := range old.ICEServers {
					if saved.CredentialRef == "" || canonicalSignalBinding(owner, old, &saved) != canonicalSignalBinding(owner, *p, server) {
						continue
					}
					server.CredentialRef, server.CredentialBindingVer = saved.CredentialRef, saved.CredentialBindingVer
					if server.CredentialBindingVer == rendezvous.BindingVersionV1Raw {
						server.URLs = slices.Clone(saved.URLs)
					}
					break
				}
			}
		}
	}
	return created, nil
}
