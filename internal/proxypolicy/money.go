package proxypolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strings"
)

// USD is an exact number of trillionths of a dollar. Floats are used only
// for projections onto older status fields.
type USD int64

const Dollar USD = 1_000_000_000_000
const Cent = Dollar / 100

var decimal = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]{1,3})?$`)
var invalidMoney = errors.New("invalid or unrepresentable USD amount")

func ParseUSD(s string) (USD, error) {
	if len(s) > 64 || !decimal.MatchString(s) {
		return 0, invalidMoney
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, invalidMoney
	}
	r.Mul(r, big.NewRat(int64(Dollar), 1))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, invalidMoney
	}
	return USD(r.Num().Int64()), nil
}

func ParseBudget(s string) (USD, error) {
	v, err := ParseUSD(s)
	if err != nil || strings.ContainsAny(s, "eE") || v < Cent || v%Cent != 0 {
		return 0, errors.New("--usd requires a positive dollar amount in whole cents (minimum $0.01)")
	}
	return v, nil
}

func (v USD) Float64() float64 { return float64(v) / float64(Dollar) }
func (v USD) String() string {
	cents := v / Cent
	if v%Cent >= Cent/2 {
		cents++
	}
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}

func (v USD) AddTokens(n int64, rate USD) (USD, error) {
	if v < 0 || n < 0 || rate < 0 || n > 0 && rate > (math.MaxInt64-v)/USD(n) {
		return 0, invalidMoney
	}
	return v + USD(n)*rate, nil
}

type USDKey struct{ Agent, Mode, Provider string }
type USDRequest struct {
	Method, Path, Model string
	Body                []byte
}
type CountTokensFunc func(context.Context, []byte) (int64, error)
type USDBiller interface {
	Preflight(context.Context, USDRequest, CountTokensFunc) (USDPlan, error)
	NewScanner(USDPlan, int, http.Header) USDScanner
}

// Bound is pure, fast and called under the quota lock. No network I/O.
type USDPlan interface{ Bound(USD) (USDBound, error) }
type USDBound struct {
	Body      []byte
	MaxCharge USD
}
type USDUsage struct {
	Input, Output int64
	Charge        USD
	Confirmed     bool
}
type USDScanner interface {
	io.Writer
	Finish() (USDUsage, error)
}

func ProviderLabel(p string) string {
	switch strings.ToLower(p) {
	case "gemini":
		return "Gemini"
	case "deepseek":
		return "DeepSeek"
	case "openrouter":
		return "OpenRouter"
	case OpenCodeConsoleProvider:
		return "OpenCode Console"
	case "openai":
		return "OpenAI"
	case "anthropic":
		return "Anthropic"
	}
	return p
}
