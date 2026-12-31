package lender

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func canRecoverCodex(r *LeaseRecord) bool {
	return r.Agent == "codex" && r.Mode == protocol.ModeProxy && r.Balance.Version == 0 &&
		r.State == protocol.LeasePaused && r.FiveHourResetsAt.IsZero() &&
		(r.PauseCause == PauseLenderReserve || r.PauseCause == PauseFiveHourBurst)
}

// A paused request never goes upstream. Ask the lender's own Codex for
// account limits, at most once per account per freshness interval, including
// failed attempts. No borrower data is passed to the command.
func (p *apiProxy) recoverCodexQuota(ctx context.Context, id string) string {
	const waiting = "agent-lend: paused until a fresh Codex 5-hour reading confirms capacity. Retry in five minutes. If unavailable, ask the lender to check Codex login and usage."
	q := p.d.quota
	rec, ok := q.GetLease(id)
	if !ok || !canRecoverCodex(&rec) {
		return waiting
	}
	started := q.now().UTC()
	p.mu.Lock()
	if started.Sub(p.lastCodexRead) < freshReadingAge {
		p.mu.Unlock()
		return waiting
	}
	p.lastCodexRead = started
	p.mu.Unlock()

	raw, err := p.creds.run(ctx, refreshCmd{name: p.creds.codexBin, args: []string{"app-server"},
		stdin: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"agent-lend","version":"1"}}}
{"jsonrpc":"2.0","method":"initialized"}
{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}
`), doneMarker: `"id":2`})
	if err != nil || ctx.Err() != nil {
		return waiting
	}
	windows := codexAccountWindows(raw, q.now())
	if windows.FiveHour == nil {
		return waiting
	}
	if _, err = q.ingestProxy(id, proxyUsage{recovery: true, startedAt: started, windows: windows}); err != nil {
		p.d.logf("proxy: persist Codex quota refresh: %v", err)
		return waiting
	}
	if r, ok := q.GetLease(id); ok && r.State == protocol.LeaseActive {
		return "agent-lend: Codex quota refreshed. Retry the request."
	}
	return waiting
}

// account/rateLimits/read returns durations in minutes and Unix seconds.
// Only the Codex bucket describes this proxy's account. A weekly-only plan
// cannot establish recovery of a previously observed 5-hour reserve.
func codexAccountWindows(raw []byte, now time.Time) proxypolicy.Windows {
	type window struct {
		UsedPercent        *float64
		WindowDurationMins int
		ResetsAt           *int64
	}
	type limits struct {
		LimitID            string
		Primary, Secondary *window
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var reply struct {
			ID     int
			Error  json.RawMessage
			Result struct {
				RateLimits          limits
				RateLimitsByLimitID map[string]limits
			}
		}
		if json.Unmarshal(line, &reply) != nil || reply.ID != 2 || reply.Error != nil {
			continue
		}
		bucket := reply.Result.RateLimits
		if byID := reply.Result.RateLimitsByLimitID; byID != nil {
			bucket = byID["codex"]
		}
		if bucket.LimitID != "" && bucket.LimitID != "codex" {
			continue
		}
		var out proxypolicy.Windows
		for _, v := range []*window{bucket.Primary, bucket.Secondary} {
			if v == nil {
				continue
			}
			var dst **proxypolicy.Window
			switch v.WindowDurationMins {
			case 300:
				dst = &out.FiveHour
			case 10080:
				dst = &out.SevenDay
			default:
				continue
			}
			if *dst != nil || v.UsedPercent == nil {
				return proxypolicy.Windows{}
			}
			used, ok := proxypolicy.UsedPercent(*v.UsedPercent)
			if !ok {
				return proxypolicy.Windows{}
			}
			w := &proxypolicy.Window{UsedPct: used}
			if v.ResetsAt != nil {
				w.ResetsAt = time.Unix(*v.ResetsAt, 0).UTC()
				if !w.ResetsAt.After(now) || w.ResetsAt.After(now.Add(time.Duration(v.WindowDurationMins)*time.Minute)) {
					return proxypolicy.Windows{}
				}
			}
			*dst = w
		}
		return out
	}
	return proxypolicy.Windows{}
}

// codexAccountCredits reads the credits of the same reply. Codex writes null
// for an account without credits (inferred); an older CLI omits the field.
func codexAccountCredits(raw []byte) proxypolicy.Credits {
	type credits struct {
		Credits json.RawMessage `json:"credits"`
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var reply struct {
			ID     int
			Error  json.RawMessage
			Result struct {
				RateLimits          credits
				RateLimitsByLimitID map[string]credits
			}
		}
		if json.Unmarshal(line, &reply) != nil || reply.ID != 2 || reply.Error != nil {
			continue
		}
		out := proxypolicy.CreditsUnknown
		for _, c := range []credits{reply.Result.RateLimits, reply.Result.RateLimitsByLimitID["codex"]} {
			var v *struct{ HasCredits, Unlimited bool }
			if len(c.Credits) == 0 || json.Unmarshal(c.Credits, &v) != nil {
				continue
			}
			if v != nil && (v.HasCredits || v.Unlimited) {
				return proxypolicy.CreditsOn
			}
			out = proxypolicy.CreditsOff
		}
		return out
	}
	return proxypolicy.CreditsUnknown
}
