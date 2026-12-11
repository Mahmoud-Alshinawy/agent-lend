package crypto

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestGenerateAndVerifyToken(t *testing.T) {
	t.Parallel()

	plaintext, hash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken() error = %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(plaintext)
	if err != nil {
		t.Fatalf("token is not valid base64url: %v", err)
	}
	if len(raw) != TokenByteLength {
		t.Errorf("decoded token length = %d, want %d", len(raw), TokenByteLength)
	}
	if len(hash) != 64 {
		t.Errorf("hash length = %d, want 64", len(hash))
	}

	tests := []struct {
		name       string
		plaintext  string
		storedHash string
		want       bool
	}{
		{name: "valid token", plaintext: plaintext, storedHash: hash, want: true},
		{name: "wrong token", plaintext: plaintext + "x", storedHash: hash, want: false},
		{name: "empty plaintext", plaintext: "", storedHash: hash, want: false},
		{name: "empty hash", plaintext: plaintext, storedHash: "", want: false},
		{name: "short hash", plaintext: plaintext, storedHash: "deadbeef", want: false},
		{name: "invalid hex hash", plaintext: plaintext, storedHash: strings.Repeat("z", 64), want: false},
		{name: "uppercase hex hash valid", plaintext: plaintext, storedHash: strings.ToUpper(hash), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := VerifyToken(tt.plaintext, tt.storedHash); got != tt.want {
				t.Errorf("VerifyToken() = %v, want %v", got, tt.want)
			}
		})
	}
}
