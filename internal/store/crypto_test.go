package store

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestEncryptLayout(t *testing.T) {
	aead, err := loadKey("", testKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"sk-ant-api03-test-secret", "", "ünïcødé ✓"} {
		enc := encrypt(aead, plain)
		raw, err := base64.StdEncoding.DecodeString(enc)
		if err != nil || len(raw) != 12+len(plain)+16 {
			t.Fatalf("layout length %d for %q (%v)", len(raw), plain, err)
		}
		// Standard layout: nonce | Seal(plaintext), so Seal with the same nonce reproduces it.
		if want := aead.Seal(append([]byte{}, raw[:12]...), raw[:12], []byte(plain), nil); !bytes.Equal(raw, want) {
			t.Fatalf("not nonce|Seal for %q", plain)
		}
		if got, err := decrypt(aead, enc); err != nil || got != plain {
			t.Fatalf("round trip %q: %q %v", plain, got, err)
		}
		if enc == encrypt(aead, plain) {
			t.Fatalf("nonce reused for %q", plain)
		}
	}
}

func TestDecryptRejects(t *testing.T) {
	aead, _ := loadKey("", testKey)
	other, _ := loadKey("", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	good := encrypt(aead, "secret")
	raw, _ := base64.StdEncoding.DecodeString(good)
	raw[len(raw)-1] ^= 1
	for name, tc := range map[string]struct {
		in    string
		other bool
	}{
		"not base64": {in: "!!!"},
		"too short":  {in: "AAEC"},
		"tampered":   {in: base64.StdEncoding.EncodeToString(raw)},
		"wrong key":  {in: good, other: true},
	} {
		a := aead
		if tc.other {
			a = other
		}
		if _, err := decrypt(a, tc.in); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestLoadKey(t *testing.T) {
	for _, bad := range []string{"nope", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		if _, err := loadKey("", bad); err == nil {
			t.Errorf("env key %q: want error", bad)
		}
	}
	path := filepath.Join(t.TempDir(), "k")
	a1, err := loadKey(path, "")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Size() != 32 || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file size %d mode %v", st.Size(), st.Mode())
	}
	a2, err := loadKey(path, "") // reuses the file
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decrypt(a2, encrypt(a1, "x")); err != nil || got != "x" {
		t.Fatalf("key file not reused: %v", err)
	}
	os.WriteFile(path, []byte("short"), 0o600)
	if _, err := loadKey(path, ""); err == nil {
		t.Fatal("short key file: want error")
	}
}
