package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// loadKey returns the AES-256-GCM cipher from envB64 (base64 of 32 bytes) or
// from keyPath (32 raw bytes, mode 0600), creating the file if missing.
func loadKey(keyPath, envB64 string) (cipher.AEAD, error) {
	var key []byte
	if envB64 != "" {
		k, err := base64.StdEncoding.DecodeString(envB64)
		if err != nil || len(k) != 32 {
			return nil, errors.New("store: SLUICE_PROVIDER_ENCRYPTION_KEY must be base64 of 32 bytes")
		}
		key = k
	} else {
		k, err := readOrCreateKeyFile(keyPath)
		if err != nil {
			return nil, err
		}
		key = k
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func readOrCreateKeyFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		k := make([]byte, 32)
		rand.Read(k)
		_, werr := f.Write(k)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			os.Remove(path)
			return nil, werr
		}
	case !errors.Is(err, fs.ErrExist):
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	k, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("store: key file %s must hold 32 bytes, has %d", path, len(k))
	}
	return k, nil
}

// encrypt returns base64(nonce12 | Seal output).
func encrypt(aead cipher.AEAD, plain string) string { return encryptBound(aead, plain, "") }

func decrypt(aead cipher.AEAD, enc string) (string, error) { return decryptBound(aead, enc, "") }

// encryptBound is encrypt with additional data: the ciphertext only opens
// with the same ad, so it cannot be copied to another row.
func encryptBound(aead cipher.AEAD, plain, ad string) string {
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plain)+aead.Overhead())
	rand.Read(nonce)
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plain), adBytes(ad)))
}

func adBytes(ad string) []byte {
	if ad == "" {
		return nil
	}
	return []byte(ad)
}

func decryptBound(aead cipher.AEAD, enc, ad string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() {
		return "", errors.New("store: malformed encrypted secret")
	}
	n := aead.NonceSize()
	plain, err := aead.Open(nil, raw[:n], raw[n:], adBytes(ad))
	if err != nil {
		return "", errors.New("store: cannot decrypt secret (wrong encryption key?)")
	}
	return string(plain), nil
}
