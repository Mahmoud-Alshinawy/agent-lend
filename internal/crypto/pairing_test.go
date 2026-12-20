package crypto

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPairingManager_GenerateAndSingleUseVerify(t *testing.T) {
	t.Parallel()

	mgr := NewPairingManager()
	code, expiresAt, err := mgr.Generate()
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if len(code) != 9 || code[4] != '-' {
		t.Fatalf("code = %q, want XXXX-XXXX format", code)
	}
	if time.Until(expiresAt) <= 4*time.Minute {
		t.Errorf("expiresAt = %v, expected ~5m from now", expiresAt)
	}

	// Case-insensitive and hyphen-free input should succeed.
	lowercaseNoHyphen := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	if err := mgr.Verify("192.168.1.20:54321", lowercaseNoHyphen); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}

	// Second use must fail (single-use).
	if err := mgr.Verify("192.168.1.20:54321", code); !errors.Is(err, ErrNoActivePairingCode) {
		t.Errorf("second Verify() error = %v, want ErrNoActivePairingCode", err)
	}
}

func TestPairingManager_ExpiryWithSynctest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		mgr := NewPairingManager()
		code, _, err := mgr.Generate()
		if err != nil {
			t.Fatalf("Generate() error = %v", err)
		}

		time.Sleep(DefaultPairingTTL - time.Second)
		synctest.Wait()

		// Advance past TTL.
		time.Sleep(2 * time.Second)
		synctest.Wait()

		if err := mgr.Verify("10.0.0.5", code); !errors.Is(err, ErrPairingCodeExpired) {
			t.Fatalf("Verify() after TTL = %v, want ErrPairingCodeExpired", err)
		}
	})
}

func TestPairingManager_GlobalBurnPreventsIPRotation(t *testing.T) {
	t.Parallel()

	mgr := NewPairingManager()
	code, _, err := mgr.Generate()
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}

	// 4 failed attempts from 4 different IPs.
	for i := 1; i <= 4; i++ {
		ip := "198.51.100." + string(rune('0'+i))
		err := mgr.Verify(ip, "0000-0000")
		if !errors.Is(err, ErrPairingCodeInvalid) {
			t.Fatalf("attempt %d error = %v, want ErrPairingCodeInvalid", i, err)
		}
	}

	// 5th failed attempt from a 5th IP burns the active code globally.
	if err := mgr.Verify("198.51.100.5", "0000-0000"); !errors.Is(err, ErrPairingCodeBurned) {
		t.Fatalf("5th attempt error = %v, want ErrPairingCodeBurned", err)
	}

	// Even the real code from a fresh 6th IP is now rejected.
	if err := mgr.Verify("198.51.100.6", code); !errors.Is(err, ErrNoActivePairingCode) {
		t.Fatalf("Verify(real code after burn) error = %v, want ErrNoActivePairingCode", err)
	}
}

func TestPairingManager_PerIPRateLimit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	mgr := NewPairingManager(WithClock(func() time.Time { return now }))

	// Regenerate between failures so the global burn doesn't mask per-IP rate limiting.
	for i := 0; i < DefaultMaxPairingAttempts; i++ {
		if _, _, err := mgr.Generate(); err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		if err := mgr.Verify("203.0.113.9:1000", "ZZZZ-ZZZZ"); !errors.Is(err, ErrPairingCodeInvalid) {
			t.Fatalf("attempt %d error = %v, want ErrPairingCodeInvalid", i+1, err)
		}
	}

	code, _, err := mgr.Generate()
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	// 6th attempt from same IP (different port) must be rate-limited.
	if err := mgr.Verify("203.0.113.9:2000", code); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("6th attempt error = %v, want ErrRateLimited", err)
	}
	// Another IP is not rate-limited and can still redeem the valid code.
	if err := mgr.Verify("203.0.113.10:2000", code); err != nil {
		t.Fatalf("other IP Verify() error = %v, want nil", err)
	}
}

func TestPairingManager_ConcurrentSingleUse(t *testing.T) {
	t.Parallel()

	mgr := NewPairingManager()
	code, _, err := mgr.Generate()
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}

	const goroutines = 16
	var successes atomic.Int32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		ip := "10.0.0." + string(rune('a'+i))
		go func(addr string) {
			defer wg.Done()
			if err := mgr.Verify(addr, code); err == nil {
				successes.Add(1)
			}
		}(ip)
	}
	wg.Wait()

	if got := successes.Load(); got != 1 {
		t.Fatalf("concurrent successes = %d, want exactly 1", got)
	}
}

func TestPairingManager_ReverseCodeLeavesInviteValid(t *testing.T) {
	t.Parallel()

	mgr := NewPairingManager()
	invite, _, err := mgr.Generate()
	if err != nil {
		t.Fatal(err)
	}
	reverse, expires, err := mgr.GenerateReverse()
	if err != nil {
		t.Fatal(err)
	}
	if reverse == invite {
		t.Fatal("reverse code equals the invite code")
	}
	if left := time.Until(expires); left > ReversePairingTTL || left <= 0 {
		t.Fatalf("reverse code expires in %v", left)
	}
	if err := mgr.Verify("192.0.2.1", reverse); err != nil {
		t.Fatalf("reverse code: %v", err)
	}
	if err := mgr.Verify("192.0.2.1", reverse); err == nil {
		t.Fatal("reverse code worked twice")
	}
	if err := mgr.Verify("192.0.2.2", invite); err != nil {
		t.Fatalf("invite after a reverse pairing: %v", err)
	}
}

func TestPairingManager_ReverseCodeAloneAndBurn(t *testing.T) {
	t.Parallel()

	mgr := NewPairingManager(WithMaxPairingAttempts(2))
	reverse, _, err := mgr.GenerateReverse()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Verify("192.0.2.1", "AAAA-AAAA"); !errors.Is(err, ErrPairingCodeInvalid) {
		t.Fatalf("wrong code = %v", err)
	}
	if err := mgr.Verify("192.0.2.2", "AAAA-AAAB"); !errors.Is(err, ErrPairingCodeBurned) {
		t.Fatalf("second wrong code = %v", err)
	}
	if err := mgr.Verify("192.0.2.3", reverse); !errors.Is(err, ErrNoActivePairingCode) {
		t.Fatalf("burned reverse code = %v", err)
	}
}
