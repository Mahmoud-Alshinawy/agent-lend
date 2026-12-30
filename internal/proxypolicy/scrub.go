package proxypolicy

import (
	"bytes"
	"io"
	"net/http"
	"strings"
)

// Redacted replaces any credential found in data bound for the borrower.
const Redacted = "[redacted]"

// minSecretLen ignores values too short to be a credential (and too likely
// to match ordinary text).
const minSecretLen = 8

// Scrubber removes known secret values from a byte stream. It holds back
// at most len(longest secret)-1 bytes so a secret split across writes is
// still caught; Close flushes the rest.
type Scrubber struct {
	w       io.Writer
	secrets [][]byte
	keep    int
	pending []byte
	flusher http.Flusher
}

// NewScrubber wraps w. Empty and short secrets are ignored.
func NewScrubber(w io.Writer, secrets ...string) *Scrubber {
	s := &Scrubber{w: w}
	s.flusher, _ = w.(http.Flusher)
	for _, v := range secrets {
		if len(v) >= minSecretLen {
			s.secrets = append(s.secrets, []byte(v))
			if len(v)-1 > s.keep {
				s.keep = len(v) - 1
			}
		}
	}
	return s
}

// Write implements io.Writer.
func (s *Scrubber) Write(p []byte) (int, error) {
	if len(s.secrets) == 0 {
		return s.w.Write(p)
	}
	s.pending = append(s.pending, p...)
	s.pending = s.replace(s.pending)
	emit := len(s.pending) - s.keep
	if emit <= 0 {
		return len(p), nil
	}
	if _, err := s.w.Write(s.pending[:emit]); err != nil {
		return 0, err
	}
	s.pending = append(s.pending[:0], s.pending[emit:]...)
	return len(p), nil
}

// Flush writes everything that can no longer start a secret, then flushes
// the underlying writer if it supports it. Streaming callers use it so SSE
// events are not delayed by the hold-back.
func (s *Scrubber) Flush() {
	if len(s.pending) > 0 {
		cut := s.safePrefix()
		if cut > 0 {
			_, _ = s.w.Write(s.pending[:cut])
			s.pending = append(s.pending[:0], s.pending[cut:]...)
		}
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// safePrefix is the length of pending that cannot be the start of a secret.
func (s *Scrubber) safePrefix() int {
	for start := 0; start < len(s.pending); start++ {
		tail := s.pending[start:]
		for _, sec := range s.secrets {
			if len(tail) < len(sec) && bytes.HasPrefix(sec, tail) {
				return start
			}
		}
	}
	return len(s.pending)
}

// Close writes the remaining bytes.
func (s *Scrubber) Close() error {
	if len(s.pending) == 0 {
		return nil
	}
	_, err := s.w.Write(s.replace(s.pending))
	s.pending = nil
	return err
}

func (s *Scrubber) replace(b []byte) []byte {
	for _, sec := range s.secrets {
		if bytes.Contains(b, sec) {
			b = bytes.ReplaceAll(b, sec, []byte(Redacted))
		}
	}
	return b
}

// ScrubString removes secrets from s.
func ScrubString(s string, secrets ...string) string {
	for _, v := range secrets {
		if len(v) >= minSecretLen {
			s = strings.ReplaceAll(s, v, Redacted)
		}
	}
	return s
}

// ScrubHeaders removes secrets from every header value.
func ScrubHeaders(h http.Header, secrets ...string) {
	for k, vs := range h {
		for i, v := range vs {
			vs[i] = ScrubString(v, secrets...)
		}
		h[k] = vs
	}
}
