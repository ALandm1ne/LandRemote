package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"landremote/internal/rendezvous"
)

var (
	errMissingSignal      = errors.New("missing signaling URL; pass --signal or configure a profile")
	errSignalSecret       = errors.New("无法读取或保存信令令牌，请重新输入")
	errSignalConfig       = errors.New("信令配置无效或无法读取，请检查配置文件")
	errSignalDraft        = errors.New("请检查配置名称、地址、证书指纹及网络规则")
	errBuiltinDestination = errors.New("内置默认信令的地址和证书随版本更新。请为自定义地址输入新令牌，或新增自建信令配置。")
	signalSaveMu          sync.Mutex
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
	ref, err := rendezvous.RandomHex(32)
	if err != nil || strings.TrimSpace(token) == "" {
		return "", errSignalSecret
	}
	path, err := signalSecretPath(dir, ref)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return "", errSignalSecret
	}
	raw := append(binding[:], token...)
	defer clear(raw)
	data, err := protectMachineSignalSecret(raw)
	if err != nil {
		return "", errSignalSecret
	}
	defer clear(data)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", errSignalSecret
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		_ = os.Remove(path)
		return "", errSignalSecret
	}
	return ref, nil
}

func removeSignalToken(dir, ref string) {
	if path, err := signalSecretPath(dir, ref); err == nil {
		_ = os.Remove(path)
	}
}

func readSignalToken(dir string, p rendezvous.SignalProfile) (string, error) {
	return readBoundSecret(dir, p.TokenRef, signalBinding(p))
}

func readBoundSecret(dir, ref string, binding [32]byte) (string, error) {
	path, err := signalSecretPath(dir, ref)
	if err != nil {
		return "", errSignalSecret
	}
	data, err := os.ReadFile(path)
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
	cfg, err := loadEffectiveProfiles(dir)
	if err != nil {
		return "", "", "", err
	}
	return resolveProfileSettings(cfg, dir, flagURL, flagPin, flagFile)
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
		if url == "" {
			url = strings.TrimSpace(legacy.URL)
		}
		if url == "" {
			url = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_URL"))
		}
		if pin == "" {
			pin = strings.TrimSpace(legacy.CertPin)
		}
		if pin == "" {
			pin = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_PIN"))
		}
		if file == "" && (strings.TrimSpace(legacy.URL) == "" || url == strings.TrimSpace(legacy.URL)) {
			file = strings.TrimSpace(legacy.TokenFile)
		}
		token = strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_TOKEN"))
		// An explicit destination override must not forward a saved file.
		if flagURL != "" && legacy.URL != "" && url != strings.TrimSpace(legacy.URL) && file == "" {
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
	source, revision string
	legacyFile       string
	builtinToken     string
}

func loadSignalSettings(dir string) (signalSettings, error) {
	cfg, err := loadEffectiveProfiles(dir)
	if err != nil {
		return signalSettings{}, err
	}
	s := signalSettings{cfg: cfg, source: "profiles"}
	if len(cfg.Profiles) == 0 {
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
	signalSaveMu.Lock()
	defer signalSaveMu.Unlock()
	old, err := loadSignalSettings(b.dir)
	if err != nil {
		return old, err
	}
	if scope, notice := b.signalOwnership(); scope != "user" && scope != "service-managed" {
		return old, errors.New(notice)
	}
	if req.Revision != old.revision {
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
		for _, ref := range created {
			removeSignalToken(b.dir, ref)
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
				ref, err := storeBoundSecret(b.dir, binding, edit.Credential)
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
			ref, err := storeSignalToken(b.dir, p, e.Token)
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
	if scope, notice := b.signalOwnership(); scope != "user" && scope != "service-managed" {
		return old, errors.New(notice)
	}
	if err := rendezvous.NewProfileStore(b.dir).Save(cfg); err != nil {
		return old, errors.New("无法保存信令配置，请检查写入权限")
	}
	created = nil
	clearWorkerStartupError(b.dir)
	for _, p := range old.cfg.Profiles {
		for _, server := range p.ICEServers {
			if ref := server.CredentialRef; ref != "" && !keep[ref] {
				removeSignalToken(b.dir, ref)
			}
		}
		if p.TokenRef != "" && !keep[p.TokenRef] {
			removeSignalToken(b.dir, p.TokenRef)
		}
	}
	return loadSignalSettings(b.dir)
}

func removeSignalPeerPolicies(dir string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	signalSaveMu.Lock()
	defer signalSaveMu.Unlock()
	store := rendezvous.NewProfileStore(dir)
	cfg, err := store.Load()
	if err != nil || len(cfg.PeerPolicies) == 0 {
		return err
	}
	changed := false
	for _, id := range ids {
		key := strings.ToLower(strings.TrimSpace(id))
		if _, ok := cfg.PeerPolicies[key]; ok {
			delete(cfg.PeerPolicies, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(cfg.PeerPolicies) == 0 {
		cfg.PeerPolicies = nil
	}
	return store.Save(cfg)
}

func clearAllSignalPeerPolicies(dir string) error {
	signalSaveMu.Lock()
	defer signalSaveMu.Unlock()
	store := rendezvous.NewProfileStore(dir)
	cfg, err := store.Load()
	if err != nil || len(cfg.PeerPolicies) == 0 {
		return err
	}
	cfg.PeerPolicies = nil
	return store.Save(cfg)
}
