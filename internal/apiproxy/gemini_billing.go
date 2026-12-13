package apiproxy

import (
	"context"
	"fmt"
	"time"
)

// Standard text rates, pico-USD per token, reviewed 2026-12-13.
// https://ai.google.dev/gemini-api/docs/pricing
// Do not apply these prices to other endpoints, service tiers or modalities.
type geminiRates struct{ input, cached, output USD }

var geminiReview = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
var flashChange = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func geminiPrice(model string, prompt int64, now time.Time) (geminiRates, error) {
	if now.Before(geminiReview) || !now.Before(geminiReview.AddDate(0, 0, 30)) {
		return geminiRates{}, ErrPricing
	}
	switch model {
	case GeminiLite:
		return geminiRates{250000, 25000, 1500000}, nil
	case GeminiFlash:
		if !now.Before(flashChange) {
			return geminiRates{1500000, 150000, 7500000}, nil
		}
		return geminiRates{750000, 75000, 3750000}, nil
	case GeminiPro:
		if prompt > 200000 {
			return geminiRates{4000000, 400000, 18000000}, nil
		}
		return geminiRates{2000000, 200000, 12000000}, nil
	}
	return geminiRates{}, ErrPricing
}

// Reserve full documented input and output limits, including hidden thinking.
// CountTokens is not a hard ceiling. Never issue an unreserved API preflight.
// These products are bounded by the three reviewed rate rows above.
func GeminiReserve(model string, now time.Time) (USD, error) {
	r, err := geminiPrice(model, 1048576, now)
	// Reserve the higher rate across the transition without applying it
	// to a completed December request.
	if err == nil && model == GeminiFlash && now.Before(flashChange) && !now.Before(flashChange.Add(-24*time.Hour)) {
		r, err = geminiPrice(model, 1048576, flashChange)
	}
	if err != nil {
		return 0, err
	}
	return 1048576*r.input + 65536*r.output, nil
}

type GeminiBiller struct{ Now func() time.Time }

type geminiPlan struct {
	now   func() time.Time
	start time.Time
	model string
	body  []byte
}

func (b GeminiBiller) Preflight(_ context.Context, r USDRequest, _ CountTokensFunc) (USDPlan, error) {
	now := b.Now
	if now == nil {
		now = time.Now
	}
	t := now()
	if r.Method != "POST" || r.Path != GeminiPath(r.Model) {
		return nil, ErrPath
	}
	if _, err := GeminiReserve(r.Model, t); err != nil {
		return nil, err
	}
	body, err := geminiBody(r.Body)
	if err != nil {
		return nil, err
	}
	return &geminiPlan{now, t, r.Model, body}, nil
}

func (p *geminiPlan) Bound(available USD) (USDBound, error) {
	amount, err := GeminiReserve(p.model, p.now())
	if err != nil {
		return USDBound{}, err
	}
	if amount > available {
		return USDBound{}, ErrInsufficient
	}
	return USDBound{Body: p.body, MaxCharge: amount}, nil
}

// CheckGeminiBudget runs before approval on both ends. A hold is not a fee.
func CheckGeminiBudget(model string, budget USD, now time.Time) error {
	needed, err := GeminiReserve(model, now)
	if err != nil {
		return err
	}
	if needed > budget {
		return fmt.Errorf("%s needs at least %s available for a safe Gemini API reservation (budget %s); choose Flash-Lite or a larger budget", model, (needed+Cent-1)/Cent*Cent, budget)
	}
	return nil
}
