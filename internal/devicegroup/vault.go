package devicegroup

import (
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"

	"landremote/internal/rendezvous"
)

const (
	vaultVersion  = 1
	vaultSaltSize = 16
)

// ErrInvalidVault covers both malformed exports and failed authentication.
var ErrInvalidVault = errors.New("devicegroup: invalid vault or recovery credentials")

// SecretKey is the second recovery factor. Keep it separate from the vault.
type SecretKey [16]byte

func NewSecretKey() (SecretKey, error) {
	var secret SecretKey
	_, err := rand.Read(secret[:])
	return secret, err
}

// VaultBlob is the exportable offline recovery envelope. Version 1 fixes the
// KDF costs so an untrusted file cannot choose memory or CPU requirements.
type VaultBlob struct {
	Version    uint32 `json:"version"`
	GroupID    string `json:"group_id"`
	Salt       []byte `json:"salt"`
	WrapNonce  []byte `json:"wrap_nonce"`
	WrappedKey []byte `json:"wrapped_key"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

func (v VaultBlob) aad(purpose string) []byte {
	b := []byte("landremote-group-vault-" + purpose + "\x00")
	b = binary.BigEndian.AppendUint32(b, v.Version)
	b = binary.BigEndian.AppendUint32(b, uint32(len(v.GroupID)))
	return append(b, v.GroupID...)
}

func (v VaultBlob) wrappingCipher(passphrase []byte, secret SecretKey) (cipher.AEAD, error) {
	if len(passphrase) == 0 || secret == (SecretKey{}) {
		return nil, ErrInvalidVault
	}
	// A fixed 16-byte suffix makes the two inputs unambiguous. Never append
	// into a caller's passphrase buffer or retain a string copy of it.
	input := make([]byte, len(passphrase)+len(secret))
	copy(input, passphrase)
	copy(input[len(passphrase):], secret[:])
	key := argon2.IDKey(input, v.Salt, 3, 64*1024, 4, chacha20poly1305.KeySize)
	clear(input)
	defer clear(key)
	return chacha20poly1305.NewX(key)
}

// sealRoot borrows root. Its owner clears it immediately after use.
func sealRoot(root ed25519.PrivateKey, passphrase []byte, secret SecretKey) (VaultBlob, error) {
	if len(root) != ed25519.PrivateKeySize {
		return VaultBlob{}, ErrInvalidVault
	}
	v := VaultBlob{
		Version:   vaultVersion,
		GroupID:   rendezvous.DeviceIDFromPublic(root.Public().(ed25519.PublicKey)),
		Salt:      make([]byte, vaultSaltSize),
		WrapNonce: make([]byte, chacha20poly1305.NonceSizeX),
		Nonce:     make([]byte, chacha20poly1305.NonceSizeX),
	}
	for _, field := range [][]byte{v.Salt, v.WrapNonce, v.Nonce} {
		if _, err := rand.Read(field); err != nil {
			return VaultBlob{}, err
		}
	}
	wrap, err := v.wrappingCipher(passphrase, secret)
	if err != nil {
		return VaultBlob{}, err
	}
	var key [chacha20poly1305.KeySize]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return VaultBlob{}, err
	}
	data, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return VaultBlob{}, err
	}
	v.WrappedKey = wrap.Seal(nil, v.WrapNonce, key[:], v.aad("key"))
	v.Ciphertext = data.Seal(nil, v.Nonce, root[:ed25519.SeedSize], v.aad("seed"))
	return v, nil
}

// withRoot confines the plaintext root to a synchronous recovery operation.
func (v VaultBlob) withRoot(passphrase []byte, secret SecretKey, fn func(ed25519.PrivateKey) error) error {
	if v.Version != vaultVersion || len(v.GroupID) != sha256.Size*2 || len(v.Salt) != vaultSaltSize ||
		len(v.WrapNonce) != chacha20poly1305.NonceSizeX || len(v.Nonce) != chacha20poly1305.NonceSizeX ||
		len(v.WrappedKey) != chacha20poly1305.KeySize+chacha20poly1305.Overhead ||
		len(v.Ciphertext) != ed25519.SeedSize+chacha20poly1305.Overhead {
		return ErrInvalidVault
	}
	wrap, err := v.wrappingCipher(passphrase, secret)
	if err != nil {
		return err
	}
	key, err := wrap.Open(nil, v.WrapNonce, v.WrappedKey, v.aad("key"))
	if err != nil {
		return ErrInvalidVault
	}
	data, err := chacha20poly1305.NewX(key)
	clear(key)
	if err != nil {
		return err
	}
	seed, err := data.Open(nil, v.Nonce, v.Ciphertext, v.aad("seed"))
	if err != nil {
		return ErrInvalidVault
	}
	root := ed25519.NewKeyFromSeed(seed)
	clear(seed)
	defer clear(root)
	if rendezvous.DeviceIDFromPublic(root.Public().(ed25519.PublicKey)) != v.GroupID {
		return ErrInvalidVault
	}
	return fn(root)
}

// ChangePassphrase re-encrypts the same root under fresh salt, key and nonces.
// Replace the old offline export, which remains valid with its old credentials.
func (v VaultBlob) ChangePassphrase(oldPassphrase, newPassphrase []byte, secret SecretKey) (VaultBlob, error) {
	var next VaultBlob
	err := v.withRoot(oldPassphrase, secret, func(root ed25519.PrivateKey) error {
		var err error
		next, err = sealRoot(root, newPassphrase, secret)
		return err
	})
	return next, err
}
