package backend

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const sealPrefix = "sealed:v1:"

type sealed struct {
	Backend
	aead cipher.AEAD // nil without a key
}

// Seal encrypts secret values with AES-256-GCM before they reach b. The
// ciphertext is bound to namespace and key: copied to another key it does not
// open. Secrets that b already has in plain text stay readable. With a nil key
// nothing is encrypted, and reading an encrypted value is an error.
func Seal(b Backend, key []byte) (Backend, error) {
	if key == nil {
		return &sealed{Backend: b}, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key has %d bytes, want 32", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return &sealed{Backend: b, aead: aead}, err
}

func (s *sealed) Set(ctx context.Context, e Entry) error {
	if err := e.Check(); err != nil {
		return err
	}
	if strings.HasPrefix(e.Value, sealPrefix) {
		return fmt.Errorf("%w value: starts with %s", ErrInvalid, sealPrefix)
	}
	if e.Secret && s.aead != nil {
		box := s.aead.Seal(nil, nil, []byte(e.Value), place(e))
		e.Value = sealPrefix + base64.StdEncoding.EncodeToString(box)
	}
	return s.Backend.Set(ctx, e)
}

func (s *sealed) Get(ctx context.Context, namespace, key string) (Entry, error) {
	e, err := s.Backend.Get(ctx, namespace, key)
	if err != nil {
		return Entry{}, err
	}
	return s.open(e)
}

func (s *sealed) List(ctx context.Context, namespace string) ([]Entry, error) {
	entries, err := s.Backend.List(ctx, namespace)
	if err != nil {
		return nil, err
	}
	for i, e := range entries {
		if entries[i], err = s.open(e); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (s *sealed) open(e Entry) (Entry, error) {
	text, ok := strings.CutPrefix(e.Value, sealPrefix)
	if !ok {
		return e, nil
	}
	if s.aead == nil {
		return Entry{}, fmt.Errorf("%s/%s is encrypted and there is no encryption key", e.Namespace, e.Key)
	}
	box, err := base64.StdEncoding.DecodeString(text)
	if err == nil {
		var plain []byte
		if plain, err = s.aead.Open(nil, nil, box, place(e)); err == nil {
			e.Value, e.Secret = string(plain), true
			return e, nil
		}
	}
	return Entry{}, errors.Join(fmt.Errorf("cannot decrypt %s/%s: wrong key, or the value was moved or changed", e.Namespace, e.Key), err)
}

func place(e Entry) []byte { return []byte(e.Namespace + "/" + e.Key) }
