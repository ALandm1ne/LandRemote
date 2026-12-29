package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"os"
	"sync/atomic"

	"landremote/internal/clientcore"
	"landremote/internal/rendezvous"
)

// SecretStore is the gomobile bridge to an app-scoped Keychain or Keystore.
// A missing item returns (nil, nil). While locked, return false from Available
// or an error from Get. Put must durably store a copy before returning.
type SecretStore interface {
	Available() bool
	Get(key string) ([]byte, error)
	Put(key string, value []byte) error
	Delete(key string) error
}

var (
	errSecretUnavailable = errors.New("secret_store_unavailable")
	errStoreLocked       = errors.New("store_locked")
	errInvalidRequest    = errors.New("invalid_request")
)

// Keep context.Context and platform diagnostics on their own sides of the
// binding. Never expose a bridge error (which may include sensitive data).
type secretStoreBridge struct {
	native SecretStore
	// A platform callback may itself initiate Close. Its owning operation
	// will join the drain after the native call returns.
	calls atomic.Int32
}

var _ clientcore.SecretStore = (*secretStoreBridge)(nil)

func (b *secretStoreBridge) Available() bool {
	b.calls.Add(1)
	defer b.calls.Add(-1)
	return b.native != nil && b.native.Available()
}

func (b *secretStoreBridge) Get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !b.Available() {
		return nil, errStoreLocked
	}
	b.calls.Add(1)
	defer b.calls.Add(-1)
	value, err := b.native.Get(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errStoreLocked
	}
	return bytes.Clone(value), nil
}

func (b *secretStoreBridge) Put(ctx context.Context, key string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.calls.Add(1)
	defer b.calls.Add(-1)
	if !b.native.Available() || b.native.Put(key, bytes.Clone(value)) != nil {
		return errStoreLocked
	}
	return nil
}

func (b *secretStoreBridge) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.calls.Add(1)
	defer b.calls.Add(-1)
	if !b.native.Available() || b.native.Delete(key) != nil {
		return errStoreLocked
	}
	return nil
}

// The native store, not a potentially changing sandbox path, scopes the key.
const identityKey = "landremote.controller.ed25519.v1"

func (s *mobileStore) loadIdentity(provision bool) error {
	ctx := context.Background()
	seed, err := s.secrets.Get(ctx, identityKey)
	if err != nil {
		return err
	}
	defer clear(seed)
	switch {
	case len(seed) == ed25519.SeedSize:
		priv := ed25519.NewKeyFromSeed(seed)
		pub := priv.Public().(ed25519.PublicKey)
		s.identity = &rendezvous.Identity{DeviceID: rendezvous.DeviceIDFromPublic(pub), Public: pub, Private: priv}
		return nil
	case !provision || len(seed) != 0:
		return errStoreLocked
	}
	id, err := rendezvous.NewEphemeralIdentity()
	if err != nil {
		return errSecretUnavailable
	}
	seed = id.Private.Seed()
	defer clear(seed)
	if err := s.secrets.Put(ctx, identityKey, seed); err != nil {
		return err
	}
	s.identity = id
	return s.checkUnlocked()
}

func (s *mobileStore) checkUnlocked() error {
	seed, err := s.secrets.Get(context.Background(), identityKey)
	defer clear(seed)
	want := s.identity.Private.Seed()
	defer clear(want)
	if err != nil || subtle.ConstantTimeCompare(seed, want) != 1 {
		return errStoreLocked
	}
	return nil
}
