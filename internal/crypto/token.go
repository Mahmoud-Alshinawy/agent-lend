package crypto

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

const TokenByteLength = 32

// GenerateToken generates a 256-bit random bearer token encoded as unpadded base64url
// along with its lowercase hex SHA-256 digest for lender-side storage.
func GenerateToken() (plaintext, hash string, err error) {
	buf := make([]byte, TokenByteLength)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate bearer token: %w", err)
	}
	plaintext = base64.RawURLEncoding.EncodeToString(buf)
	return plaintext, HashToken(plaintext), nil
}

// HashToken returns the lowercase hex SHA-256 digest of a bearer token.
func HashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// VerifyToken hashes plaintext and compares it against storedHash in constant time.
func VerifyToken(plaintext, storedHash string) bool {
	if plaintext == "" || len(storedHash) != sha256.Size*2 {
		return false
	}
	expectedDigest, err := hex.DecodeString(storedHash)
	if err != nil || len(expectedDigest) != sha256.Size {
		return false
	}
	gotDigest := sha256.Sum256([]byte(plaintext))
	return subtle.ConstantTimeCompare(gotDigest[:], expectedDigest) == 1
}
