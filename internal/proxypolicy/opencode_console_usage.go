package proxypolicy

import (
	"bytes"
	"encoding/json"
	"math/big"
)

type openCodeConsoleScanner struct {
	*UsageScanner
	plan          *openCodeConsolePlan
	usage         *USDUsage
	bad, terminal bool
}

func (s *openCodeConsoleScanner) consume(data []byte) {
	if s.bad || s.terminal {
		s.bad = true
		return
	}
	if s.sse && bytes.Equal(data, []byte("[DONE]")) {
		s.terminal = true
		return
	}
	row, err := ParseBody(data)
	if err != nil || string(row["type"]) == `"error"` || (row["error"] != nil && string(row["error"]) != "null") {
		s.bad = true
		return
	}
	if raw := row["model"]; raw != nil {
		var model string
		if json.Unmarshal(raw, &model) != nil || model != OpenCodeConsoleModel {
			s.bad = true
			return
		}
	}
	// Only the last data event before [DONE] can establish the charge.
	if s.usage != nil {
		s.bad = true
		return
	}
	if row["usage"] == nil || string(row["usage"]) == "null" {
		return
	}
	if choices := row["choices"]; s.sse && choices != nil {
		var entries []json.RawMessage
		if json.Unmarshal(choices, &entries) != nil || entries == nil || len(entries) != 0 {
			s.bad = true
			return
		}
	}
	s.usage, err = s.plan.parseUsage(row["usage"])
	s.bad = err != nil
}

func (s *openCodeConsoleScanner) Finish() (USDUsage, error) {
	s.Close()
	if s.bad || s.dropped || s.usage == nil || (s.plan.stream && !s.sse) || (s.sse && !s.terminal) {
		return USDUsage{}, errUncertain
	}
	return *s.usage, nil
}

// As documented at https://opencode.ai/docs/console/api/inference/, the final
// cost is USD charged to the workspace balance. Other billing sources may be
// free, a subscription allowance or a provider estimate.
func (p *openCodeConsolePlan) parseUsage(raw []byte) (*USDUsage, error) {
	usage, err := ParseBody(raw)
	if err != nil {
		return nil, errUncertain
	}
	var in, out *int64
	if json.Unmarshal(usage["prompt_tokens"], &in) != nil || json.Unmarshal(usage["completion_tokens"], &out) != nil ||
		in == nil || out == nil || *in < 0 || *in > p.Context || *out < 0 || *out > p.Output {
		return nil, errUncertain
	}
	billing, err := ParseBody(usage["opencode"])
	var source string
	if err != nil || json.Unmarshal(billing["billing_source"], &source) != nil || source != "balance" ||
		(billing["estimated"] != nil && string(billing["estimated"]) != "false") ||
		(billing["allowance"] != nil && string(billing["allowance"]) != "null") {
		return nil, errUncertain
	}
	cost, err := parseOpenCodeCost(usage["cost"])
	if err != nil || cost <= 0 {
		return nil, errUncertain
	}
	if raw := billing["list_cost"]; raw != nil {
		list, err := parseOpenCodeCost(raw)
		if err != nil || list < cost {
			return nil, errUncertain
		}
	}
	// Pass through even a confirmed overrun so the ledger can suspend lending.
	return &USDUsage{Input: *in, Output: *out, Charge: cost, Confirmed: true}, nil
}

func parseOpenCodeCost(raw json.RawMessage) (USD, error) {
	value := string(raw)
	if amount, err := ParseUSD(value); err == nil {
		return amount, nil
	}
	// The JSON number can carry more decimal places than the ledger. Round
	// these amounts up to the next pico-dollar so the charge is fully covered.
	if len(value) > 64 || !decimal.MatchString(value) {
		return 0, invalidMoney
	}
	r, ok := new(big.Rat).SetString(value)
	if !ok {
		return 0, invalidMoney
	}
	r.Mul(r, big.NewRat(int64(Dollar), 1))
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(r.Num(), r.Denom(), remainder)
	if remainder.Sign() != 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return 0, invalidMoney
	}
	return USD(quotient.Int64()), nil
}
