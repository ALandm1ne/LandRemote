package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"landremote/internal/rendezvous"
)

const (
	signalCurrent   = "signal-profiles.json"
	signalPrevious  = "signal-profiles.prev.json"
	signalDowngrade = "signal-profiles.v1.last-good.json"
	signalJournal   = "signal-tx.journal"
	signalMaxBytes  = 1 << 20
	signalSecretMax = 64 << 10
)

var (
	errSignalConflict  = errors.New("signaling configuration changed")
	errSignalRecovery  = errors.New("signaling transaction requires recovery")
	errSignalMigration = errors.New("signaling migration requires review")
)

// Both store kinds use the same commit protocol. The machine opener is
// constructed from a verified B2 store, never from a caller-supplied path.
type signalStore struct {
	open    func(context.Context) (signalFiles, error)
	subject func() (string, error)
}

type signalFiles interface {
	Close() error
	Read(string, int) ([]byte, error)
	Publish(string, []byte, bool) error
	Remove(string) error
	CreateSecret(string, []byte) error
	ReadSecret(string, int) ([]byte, error)
	Secrets() (map[string]time.Time, error)
	RemoveSecret(string) error
	RetireSecret(string, string) error
	HoldRuntime() (func(), error)
	NoRuntime() bool
}

func init() {
	rendezvous.RegisterProfileReader(readCommittedSignalProfiles)
}

// A crashed restore can leave a V1 document, or no document at all, with
// an outstanding journal. Resolve that transaction before the V1 reader
// decides whether it may fall back to the legacy server.
func readCommittedSignalProfiles(dir, name string, limit int) ([]byte, error) {
	raw, err := readStandaloneSignalFile(dir, name, limit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errSignalConfig
	}
	_, pending := readStandaloneSignalFile(dir, signalJournal, signalMaxBytes)
	if errors.Is(pending, os.ErrNotExist) {
		return raw, err
	}
	if pending != nil {
		return nil, errSignalRecovery
	}
	r, e := standaloneSignalStore(dir).runtimeSnapshot(context.Background(), false)
	if e != nil {
		return nil, errSignalRecovery
	}
	defer r.release()
	if r.State == rendezvous.ConfigStateAbsent {
		return nil, os.ErrNotExist
	}
	return r.raw, nil
}

func standaloneSignalStore(dir string) signalStore {
	if dir == "" {
		dir = rendezvous.DefaultStateDir
	}
	root, err := signalStatePath(dir)
	return signalStore{
		subject: func() (string, error) {
			if err != nil || !standaloneSignalOwner() {
				return "", errManagedUnavailable
			}
			return signalSubject(root, false)
		},
		open: func(ctx context.Context) (signalFiles, error) {
			if err != nil || !standaloneSignalOwner() {
				return nil, errManagedUnavailable
			}
			path, e := signalSecretPath(root, strings.Repeat("0", 64))
			if e != nil {
				return nil, e
			}
			return openStandaloneSignalFiles(ctx, root, filepath.Dir(path))
		},
	}
}

func (s signalStore) lock(ctx context.Context) (signalFiles, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	f, err := s.open(wait)
	if err != nil {
		return nil, "", err
	}
	owner, err := s.subject()
	if err != nil || owner == "" {
		f.Close()
		return nil, "", errManagedUnavailable
	}
	return f, owner, nil
}

func (s signalStore) check(ctx context.Context, owner string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if actual, err := s.subject(); err != nil || owner == "" || actual != owner {
		return errManagedUnavailable
	}
	return nil
}

func signalDigest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type signalDisk struct {
	rendezvous.ProfileSnapshot
	raw      []byte
	revision string
}

func readSignalDisk(f signalFiles, name, owner string) (signalDisk, error) {
	var d signalDisk
	raw, err := f.Read(name, signalMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		d.State = rendezvous.ConfigStateAbsent
		d.revision = signalDigest(nil)
		return d, nil
	}
	if err != nil {
		return d, errSignalConfig
	}
	d.ProfileSnapshot, err = rendezvous.DecodeProfileSnapshot(raw)
	if err != nil {
		return signalDisk{}, errSignalConfig
	}
	if d.V2.Version == 2 && !signalOwnerMatches(d.V2, owner) {
		return signalDisk{}, errSignalSecret
	}
	d.raw, d.revision = raw, signalDigest(raw)
	return d, nil
}

func signalOwnerMatches(v rendezvous.LocalProfileV2, owner string) bool {
	if v.OwnerSubject == "" {
		return len(v.TokenRefs) == 0 && len(v.ICECredentialRefs) == 0
	}
	return v.OwnerSubject == owner
}

type signalCommit struct {
	Revision       string
	Config         rendezvous.ProfileConfigV2
	Tokens         map[string]signalTokenEdit
	ICECredentials map[string]map[int]iceCredentialEdit
	// Only the trusted caller supplies the current paired projection and
	// startup options. Confirmation is bound to the precise reviewed changes.
	Peers     []rendezvous.PeerRecord
	Options   MigrationOptions
	Confirmed []MigrationWarning
}

type signalTxRecord struct {
	ID     string   `json:"tx_id"`
	Base   string   `json:"base_sha256"`
	Target string   `json:"target_sha256"`
	Refs   []string `json:"new_refs"`
}

func validSignalHash(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil && strings.ToLower(s) == s
}

func readSignalJournal(f signalFiles) (*signalTxRecord, error) {
	raw, err := f.Read(signalJournal, signalMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var j signalTxRecord
	if err != nil || jsonv2.Unmarshal(raw, &j, jsonv2.RejectUnknownMembers(true)) != nil ||
		!validSignalHash(j.ID) || !validSignalHash(j.Base) || !validSignalHash(j.Target) || j.Refs == nil {
		return nil, errSignalRecovery
	}
	for _, r := range j.Refs {
		if !validSignalHash(r) {
			return nil, errSignalRecovery
		}
	}
	return &j, nil
}

// A publish is atomic. Only the exact base or the verified target can
// complete an interrupted commit. Never silently restore previous or V1.
func finishSignalJournal(f signalFiles, d signalDisk, owner string, j *signalTxRecord) error {
	if j == nil {
		return nil
	}
	if d.revision != j.Target && d.revision != j.Base {
		return errSignalRecovery
	}
	if err := verifySignalSecrets(f, d, owner); err != nil {
		return err
	}
	if f.Remove(signalJournal) != nil {
		return errSignalRecovery
	}
	return nil
}

func (s signalStore) saveV2(ctx context.Context, req signalCommit) (signalDisk, error) {
	f, owner, err := s.lock(ctx)
	if err != nil {
		return signalDisk{}, err
	}
	defer f.Close()
	old, err := readSignalDisk(f, signalCurrent, owner)
	if err != nil {
		return old, err
	}
	if req.Revision != old.revision {
		return old, errSignalConflict
	}
	pending, err := readSignalJournal(f)
	if err != nil {
		return old, err
	}
	if err = finishSignalJournal(f, old, owner, pending); err != nil {
		return old, err
	}
	// Copy through the public schema. Never trust local references attached
	// to a caller's in-memory draft, including on a migration retry.
	raw, err := json.Marshal(req.Config)
	if err != nil {
		return old, errSignalDraft
	}
	var cfg rendezvous.ProfileConfigV2
	if json.Unmarshal(raw, &cfg) != nil || rendezvous.ValidateProfileV2(cfg) != nil {
		return old, errSignalDraft
	}
	prior := old.V2
	if old.V1.Version == 1 {
		m, e := MigrateSignalV1(old.raw, req.Peers, req.Options)
		if e != nil {
			return old, e
		}
		after, e := ComputeEffectiveV2(cfg, req.Peers)
		if e != nil {
			return old, e
		}
		if differences := MigrationDiffGate(m.Before, after); len(differences) > 0 && !slices.Equal(differences, req.Confirmed) {
			return old, errSignalMigration
		}
		prior = m.Local
		if err = verifySignalSecrets(f, old, owner); err != nil {
			return old, err
		}
	}
	if err = rendezvous.ValidateProfileV2Transition(prior.ProfileConfigV2, cfg); err != nil {
		return old, errSignalDraft
	}
	next := rendezvous.LocalProfileV2{ProfileConfigV2: cfg, OwnerSubject: owner}
	refs, err := prepareSignalCredentials(f, owner, prior, &next, req)
	if err != nil {
		return old, err
	}
	data, err := rendezvous.EncodeLocalProfileV2(next)
	if err != nil {
		return old, errSignalDraft
	}
	// Preflight before touching the rollback baseline. Check again from
	// newly opened handles after publication.
	candidate, err := rendezvous.DecodeProfileSnapshot(data)
	if err != nil {
		return old, errSignalDraft
	}
	if err = verifySignalSecrets(f, signalDisk{ProfileSnapshot: candidate}, owner); err != nil {
		return old, err
	}
	if err = s.check(ctx, owner); err != nil {
		return old, err
	}
	if old.V1.Version == 1 {
		base, e := readSignalDisk(f, signalDowngrade, owner)
		if e != nil {
			return old, e
		}
		if base.State == rendezvous.ConfigStateAbsent {
			if e = f.Publish(signalDowngrade, old.raw, false); e != nil {
				return old, e
			}
		} else if base.V1.Version != 1 {
			return old, errSignalRecovery
		}
	}
	return s.publish(ctx, f, owner, old, data, refs)
}

func (s signalStore) publish(ctx context.Context, f signalFiles, owner string, old signalDisk, data []byte, refs []string) (signalDisk, error) {
	id, err := rendezvous.RandomHex(32)
	if err != nil {
		return old, errSignalConfig
	}
	if refs == nil {
		refs = []string{}
	}
	j := signalTxRecord{ID: id, Base: old.revision, Target: signalDigest(data), Refs: refs}
	raw, err := json.Marshal(j)
	if err != nil || len(raw) > signalMaxBytes {
		return old, errSignalConfig
	}
	if err = f.Publish(signalJournal, raw, false); err != nil {
		return old, err
	}
	if old.raw != nil {
		if err = f.Publish(signalPrevious, old.raw, true); err != nil {
			return old, err
		}
	}
	if err = s.check(ctx, owner); err != nil {
		return old, err
	}
	if current, e := readSignalDisk(f, signalCurrent, owner); e != nil || current.revision != old.revision {
		return old, errSignalConflict
	}
	if err = f.Publish(signalCurrent, data, true); err != nil {
		return old, err
	}
	current, err := readSignalDisk(f, signalCurrent, owner)
	if err != nil || current.revision != j.Target || s.check(ctx, owner) != nil {
		return old, errSignalRecovery
	}
	if err = finishSignalJournal(f, current, owner, &j); err != nil {
		return old, err
	}
	return current, nil
}

// This restores only the signaling document. Peer revocations, identities
// and control policy are never part of a signaling transaction.
func (s signalStore) restoreV1(ctx context.Context, revision string) error {
	f, owner, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	current, err := readSignalDisk(f, signalCurrent, owner)
	if err != nil {
		return err
	}
	if current.revision != revision || current.V2.Version != 2 {
		return errSignalConflict
	}
	j, err := readSignalJournal(f)
	if err != nil {
		return err
	}
	if err = finishSignalJournal(f, current, owner, j); err != nil {
		return err
	}
	base, err := readSignalDisk(f, signalDowngrade, owner)
	if err != nil || base.V1.Version != 1 {
		return errSignalRecovery
	}
	if err = verifySignalSecrets(f, base, owner); err != nil {
		return err
	}
	_, err = s.publish(ctx, f, owner, current, base.raw, nil)
	return err
}

// visitSignalSecrets is shared by preflight, recovery and GC. Even optional
// credentials are live references when present.
func visitSignalSecrets(d signalDisk, owner string, visit func(string, [32]byte) error) error {
	for _, p := range d.V1.Profiles {
		if p.TokenRef != "" {
			if err := visit(p.TokenRef, signalBinding(p)); err != nil {
				return err
			}
		}
		for _, server := range p.ICEServers {
			if server.CredentialRef != "" {
				if err := visit(server.CredentialRef, iceBinding(p.ID, server)); err != nil {
					return err
				}
			}
		}
	}
	for _, p := range d.V2.Profiles {
		if p.TokenRef != "" {
			if err := visit(p.TokenRef, signalBindingV2(owner, p)); err != nil {
				return err
			}
		} else if p.TokenRequired {
			// A rotated built-in may now require a different token or none.
			// No other missing reference can be satisfied by the binary.
			if bp, _, ok := builtinDefaultSignalProfile(); !ok || p.ID != bp.ID || p.Mode != bp.Mode {
				return errSignalSecret
			}
		}
		for _, server := range p.ICEServers {
			if server.CredentialRef != "" {
				if err := visit(server.CredentialRef, iceBindingV2(owner, p, server)); err != nil {
					return err
				}
			} else if server.CredentialRequired {
				return errSignalSecret
			}
		}
	}
	return nil
}

func verifySignalSecrets(f signalFiles, d signalDisk, owner string) error {
	return visitSignalSecrets(d, owner, func(ref string, binding [32]byte) error {
		raw, err := decryptSignalCredential(f, ref, binding)
		clear(raw)
		return err
	})
}

// The writer lock excludes new snapshot admissions. A separate shared
// lifetime lease continues to protect old generations after B and C replace
// A, including in other processes. Uncertainty always suppresses collection.
func collectSignalSecrets(f signalFiles, owner string, current signalDisk, j *signalTxRecord, now time.Time) error {
	if !f.NoRuntime() {
		return nil
	}
	keep := map[string]bool{}
	if j != nil {
		for _, ref := range j.Refs {
			keep[ref] = true
		}
	}
	retain := func(ref string, _ [32]byte) error {
		if !validSignalHash(ref) {
			return errSignalRecovery
		}
		keep[ref] = true
		return nil
	}
	if err := visitSignalSecrets(current, owner, retain); err != nil {
		return err
	}
	for _, name := range []string{signalPrevious, signalDowngrade} {
		d, err := readSignalDisk(f, name, owner)
		if err != nil {
			return err
		}
		if d.State == rendezvous.ConfigStateAbsent {
			continue
		}
		if name == signalDowngrade && d.V1.Version != 1 {
			return errSignalRecovery
		}
		if err = visitSignalSecrets(d, owner, retain); err != nil {
			return err
		}
	}
	secrets, err := f.Secrets()
	if err != nil {
		return err
	}
	cutoff := now.Add(-5 * time.Minute)
	for ref, created := range secrets {
		if !validSignalHash(ref) || keep[ref] || created.IsZero() || !created.Before(cutoff) {
			continue
		}
		if err = f.RemoveSecret(ref); err != nil {
			return err
		}
	}
	return nil
}

type signalRuntimeSnapshot struct {
	signalDisk
	release func()
	store   signalStore
	owner   string
}

var signalColdStarts sync.Map

func (s signalStore) startRuntime(ctx context.Context) (signalRuntimeSnapshot, error) {
	owner, err := s.subject()
	if err != nil {
		return signalRuntimeSnapshot{}, err
	}
	_, started := signalColdStarts.LoadOrStore(owner, true)
	r, err := s.runtimeSnapshot(ctx, !started)
	if err != nil && !started {
		signalColdStarts.Delete(owner)
	}
	return r, err
}

// Call once at cold start and retain the lease through the last reconnect.
// Saving does no collection. A malformed rollback artifact stops GC.
func (s signalStore) runtimeSnapshot(ctx context.Context, cold bool) (signalRuntimeSnapshot, error) {
	var r signalRuntimeSnapshot
	f, owner, err := s.lock(ctx)
	if err != nil {
		return r, err
	}
	defer f.Close()
	d, err := readSignalDisk(f, signalCurrent, owner)
	if err != nil {
		return r, err
	}
	j, err := readSignalJournal(f)
	if err != nil {
		return r, err
	}
	if err = verifySignalSecrets(f, d, owner); err != nil {
		return r, err
	}
	if err = s.check(ctx, owner); err != nil {
		return r, err
	}
	if j != nil && j.Target != d.revision && j.Base != d.revision {
		return r, errSignalRecovery
	}
	if cold {
		if err = collectSignalSecrets(f, owner, d, j, time.Now()); err != nil {
			return r, err
		}
	}
	if err = finishSignalJournal(f, d, owner, j); err != nil {
		return r, err
	}
	release, err := f.HoldRuntime()
	if err != nil {
		return r, err
	}
	d.V1 = reconcileBuiltinProfile(d.V1)
	return signalRuntimeSnapshot{signalDisk: d, release: release, store: s, owner: owner}, nil
}

func (r signalRuntimeSnapshot) token(ctx context.Context, p rendezvous.SignalProfileV2) (string, error) {
	if token, ok := builtinTokenFor(signalDestinationV1(p)); ok {
		return token, nil
	}
	return r.readToken(ctx, p.TokenRef, p.TokenRequired, signalBindingV2(r.owner, p))
}

// A binary WSS rotation does not change the TURN destination. Use the
// verified on-disk binding only for the exact built-in projection, never
// for an arbitrary URL or pin override.
func (r signalRuntimeSnapshot) iceBinding(p rendezvous.SignalProfileV2, spec rendezvous.ICEServerSpec) [32]byte {
	if p.ID == builtinSignalProfileID && p.TokenRef == "" {
		if bp, _, ok := builtinDefaultSignalProfile(); ok && sameSignalDestination(bp, signalDestinationV1(p)) {
			for _, saved := range r.V2.Profiles {
				if saved.ID == p.ID && saved.Mode == p.Mode && saved.TokenRef == "" {
					return iceBindingV2(r.owner, saved, spec)
				}
			}
		}
	}
	return iceBindingV2(r.owner, p, spec)
}

func (r signalRuntimeSnapshot) readToken(ctx context.Context, ref string, required bool, binding [32]byte) (string, error) {
	if ref == "" {
		if required {
			return "", errSignalSecret
		}
		return "", nil
	}
	f, owner, err := r.store.lock(ctx)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if owner != r.owner {
		return "", errSignalSecret
	}
	value, err := decryptSignalCredential(f, ref, binding)
	defer clear(value)
	return string(value), err
}
