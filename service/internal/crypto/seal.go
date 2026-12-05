// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package crypto seals stored channel credentials.
package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

const (
	MinKEKBytes = 32
	keyMarker   = "SC-SEALED-KEY\x00\x00\x01"
	keyIDSize   = 8
	headerSize  = len(keyMarker) + keyIDSize
)

var errDecrypt = errors.New("credential could not be decrypted (wrong key or tampered)")

type sealingKey []byte

func (k sealingKey) id() [keyIDSize]byte {
	sum := sha256.Sum256(k)
	return [keyIDSize]byte(sum[:keyIDSize])
}

// Sealer encrypts credentials under a per-scope derived key.
type Sealer struct {
	legacy  sealingKey
	current sealingKey
	keys    map[[keyIDSize]byte]sealingKey
}

func NewSealer(kek []byte) (*Sealer, error) {
	if len(kek) < MinKEKBytes {
		return nil, fmt.Errorf("credential encryption key must be at least %d bytes, got %d", MinKEKBytes, len(kek))
	}
	return &Sealer{legacy: bytes.Clone(kek)}, nil
}

// NewRotatingSealer reads legacy credentials with signingKey and keyed
// credentials with encryptionKey or a previous encryption key.
func NewRotatingSealer(signingKey, encryptionKey []byte, previousKeys [][]byte) (*Sealer, error) {
	s, err := NewSealer(signingKey)
	if err != nil {
		return nil, err
	}
	if len(encryptionKey) == 0 {
		if len(previousKeys) != 0 {
			return nil, errors.New("previous encryption keys require an encryption key")
		}
		return s, nil
	}
	if len(encryptionKey) < MinKEKBytes {
		return nil, fmt.Errorf("encryption key must be at least %d bytes", MinKEKBytes)
	}
	if bytes.Equal(encryptionKey, signingKey) {
		return nil, errors.New("encryption key must differ from signing key")
	}
	s.current = bytes.Clone(encryptionKey)
	s.keys = map[[keyIDSize]byte]sealingKey{s.current.id(): s.current}
	for i, previous := range previousKeys {
		if len(previous) < MinKEKBytes {
			return nil, fmt.Errorf("previous encryption key %d must be at least %d bytes", i+1, MinKEKBytes)
		}
		key := sealingKey(previous)
		id := key.id()
		if existing, ok := s.keys[id]; ok && !bytes.Equal(existing, key) {
			return nil, errors.New("encryption keys have conflicting identifiers")
		}
		s.keys[id] = bytes.Clone(key)
	}
	return s, nil
}

func (k sealingKey) dek(scope string) []byte {
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte("secrets:" + scope))
	return mac.Sum(nil)
}

// Seal writes nonce || ciphertext in legacy mode, or marker || key ID ||
// nonce || ciphertext when a separate encryption key is configured.
func (s *Sealer) Seal(scope, plaintext string) ([]byte, error) {
	if plaintext == "" {
		return nil, nil
	}
	key := s.legacy
	var header []byte
	if s.current != nil {
		key = s.current
		id := key.id()
		header = append([]byte(keyMarker), id[:]...)
	}
	gcm, err := key.gcm(scope)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return append(header, gcm.Seal(nonce, nonce, []byte(plaintext), []byte(scope))...), nil
}

func (s *Sealer) RotationEnabled() bool { return s.current != nil }

func IsLegacy(sealed []byte) bool {
	return len(sealed) != 0 && !bytes.HasPrefix(sealed, []byte(keyMarker))
}

func (s *Sealer) NeedsRotation(sealed []byte) bool {
	if !s.RotationEnabled() || len(sealed) == 0 {
		return false
	}
	id := s.current.id()
	return len(sealed) < headerSize || IsLegacy(sealed) ||
		!bytes.Equal(sealed[len(keyMarker):headerSize], id[:])
}

// Open selects the key from the envelope, or uses the signing key for
// legacy bytes.
func (s *Sealer) Open(scope string, sealed []byte) (string, error) {
	if len(sealed) == 0 {
		return "", nil
	}
	if !s.RotationEnabled() || IsLegacy(sealed) {
		return s.legacy.open(scope, sealed)
	}
	if len(sealed) < headerSize {
		return "", errDecrypt
	}
	key, ok := s.keys[[keyIDSize]byte(sealed[len(keyMarker):headerSize])]
	if !ok {
		return "", errDecrypt
	}
	return key.open(scope, sealed[headerSize:])
}

func (k sealingKey) open(scope string, sealed []byte) (string, error) {
	gcm, err := k.gcm(scope)
	if err != nil {
		return "", err
	}
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("sealed credential is truncated")
	}
	nonce, ct := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	out, err := gcm.Open(nil, nonce, ct, []byte(scope))
	if err != nil {
		return "", errDecrypt
	}
	return string(out), nil
}

func (k sealingKey) gcm(scope string) (cipher.AEAD, error) {
	block, err := aes.NewCipher(k.dek(scope))
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aes-gcm: %w", err)
	}
	return gcm, nil
}
