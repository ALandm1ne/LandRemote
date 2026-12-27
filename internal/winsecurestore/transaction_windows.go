package winsecurestore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"strings"
)

const (
	objects      = serviceRoot + "/state/objects"
	generations  = serviceRoot + "/state/generations"
	transactions = serviceRoot + "/state/transactions"
)

func validHex(id string, length int) bool {
	if len(id) != length || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validID(id string) bool {
	return validHex(id, 32) && id != "00000000000000000000000000000000"
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Serialize the read/compare/publish/readback cycle across processes.
func (s *Store) write(key string, update func(*object) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.directory(key)
	if err != nil {
		return err
	}
	lock, err := s.openLock(StateLock)
	if err != nil {
		return err
	}
	if err := lock.take(activeByte, true); err != nil {
		return errors.Join(err, lock.close())
	}
	return errors.Join(update(dir), lock.close())
}

func (s *Store) stage(key, id string, data []byte) error {
	if len(data) == 0 || len(data) > maxPayload || id != digest(data) {
		return fs.ErrInvalid
	}
	return s.write(key, func(dir *object) error {
		got, err := readFile(dir, id, maxPayload, nil)
		if errors.Is(err, fs.ErrNotExist) {
			return publish(dir, id, data, false)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(got, data) {
			return ErrUntrusted
		}
		return nil
	})
}

// StageObject and StageManifest are immutable and idempotent. The filename
// is the lowercase SHA-256 digest of the exact serialized content.
func (s *Store) StageObject(id string, data []byte) error {
	return s.stage(objects, id, data)
}

func (s *Store) StageManifest(id string, data []byte) error {
	return s.stage(generations, id, data)
}

func (s *Store) RecordTransaction(id string, data []byte) error {
	if !validID(id) {
		return fs.ErrInvalid
	}
	return s.write(transactions, func(dir *object) error {
		_, err := readFile(dir, id, maxPayload, nil)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return publish(dir, id, data, err == nil)
	})
}

var ErrConflict = errors.New("CURRENT changed")

// PublishCurrent is the only authorization commit point. A nil previous
// value means first installation, never an unconditional replacement.
func (s *Store) PublishCurrent(previous, next []byte) error {
	return s.write(serviceRoot, func(dir *object) error {
		got, err := readFile(dir, "CURRENT", maxPayload, nil)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if previous != nil {
				return ErrConflict
			}
		case err != nil:
			return err
		case previous == nil || !bytes.Equal(previous, got):
			return ErrConflict
		}
		return publish(dir, "CURRENT", next, previous != nil)
	})
}
