// Package password hashes and checks portal passwords with PBKDF2-HMAC-SHA256
// from the standard library. A hash is a self-describing string,
//
//	pbkdf2-sha256$<iterations>$<base64 salt>$<base64 key>
//
// so the iteration count can be raised later without breaking stored hashes.
package password

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// MinLength and MaxLength bound a password, in characters.
	MinLength = 10
	MaxLength = 256

	scheme  = "pbkdf2-sha256"
	saltLen = 16
	keyLen  = 32
	// maxIterations bounds the work a stored hash can ask for.
	maxIterations = 10_000_000
)

// Iterations is the PBKDF2 work factor of new hashes. Tests lower it; Verify
// always uses the count stored in the hash.
var Iterations = 600_000

// ErrLength is returned for a password outside MinLength..MaxLength.
var ErrLength = errors.New("password must be 10 to 256 characters")

// Check reports whether pw has an acceptable length.
func Check(pw string) error {
	if n := utf8.RuneCountInString(pw); n < MinLength || n > MaxLength {
		return ErrLength
	}
	return nil
}

// Hash returns the self-describing hash of pw with a fresh 16-byte salt.
func Hash(pw string) (string, error) {
	if err := Check(pw); err != nil {
		return "", err
	}
	salt := make([]byte, saltLen)
	rand.Read(salt)
	return encode(pw, salt, Iterations)
}

func encode(pw string, salt []byte, iterations int) (string, error) {
	key, err := pbkdf2.Key(sha256.New, pw, salt, iterations, keyLen)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{scheme, strconv.Itoa(iterations),
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)}, "$"), nil
}

// Verify reports whether pw matches hash, comparing in constant time. A
// malformed or empty hash never matches.
func Verify(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != scheme {
		return false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 1 || n > maxIterations {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, n, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// Waste spends the time of one Verify at the current work factor and reports
// false. Sign-in calls it for an email without a password, so an unknown
// address answers as slowly as a wrong password.
func Waste(pw string) bool {
	var salt [saltLen]byte
	pbkdf2.Key(sha256.New, pw, salt[:], Iterations, keyLen)
	return false
}

// ReadLine extracts a password from the first line of b, as typed on a
// terminal or piped to the recovery command: the line ending is dropped,
// nothing else is trimmed.
func ReadLine(b []byte) string {
	s := string(b)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSuffix(s, "\r")
}
