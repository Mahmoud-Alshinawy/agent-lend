package config

import (
	"bytes"
	"os"
	"runtime"
	"testing"
)

func TestGeminiCredential(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	if p.SaveGeminiKey([]byte("invalid")) == nil {
		t.Fatal("bad key accepted")
	}
	key := []byte("fake-test-gemini-key-0123456")
	if err := p.SaveGeminiKey(key); err != nil {
		t.Fatal(err)
	}
	v, err := p.GeminiKey()
	if err != nil || v != string(key) {
		t.Fatal("key read failed", err)
	}
	if runtime.GOOS == "windows" {
		b, err := os.ReadFile(p.geminiPath())
		if err != nil || bytes.Contains(b, key) {
			t.Fatal("unprotected credential")
		}
	} else {
		if err := os.Chmod(p.geminiPath(), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := p.GeminiKey(); err == nil {
			t.Fatal("permissive credential accepted")
		}
	}
	if err := p.RemoveGeminiKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GeminiKey(); !os.IsNotExist(err) {
		t.Fatal("key still present")
	}
}
