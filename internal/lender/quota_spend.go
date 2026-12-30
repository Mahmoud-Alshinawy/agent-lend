package lender

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

type usdHold struct {
	ID     uint64          `json:"id"`
	Amount proxypolicy.USD `json:"amount"`
}

var errLedger = errors.New("USD ledger unavailable; no further requests authorized")

func restoreUSD(r *LeaseRecord, now time.Time) error {
	b := &r.Balance
	if b.Version == 0 && !protocol.UsesUSD(r.Agent, r.Mode) {
		return nil
	}
	if b.Version != protocol.USDVersion {
		if !r.IsTerminal() {
			r.State = protocol.LeaseExpired
			r.EndedAt = &now
		}
		return nil
	}
	if b.Limit < proxypolicy.Cent || b.Limit%proxypolicy.Cent != 0 || b.Limit.Float64() != r.MaxUSD || b.Confirmed < 0 || b.Calculated < 0 || b.Calculated > math.MaxInt64-b.Confirmed || b.Spent().Float64() != r.UsedUSD || b.Reserved < 0 || b.Uncertain < 0 || b.Reserved > b.Limit || b.Uncertain > b.Limit-b.Reserved {
		return errLedger
	}
	left := b.Reserved
	for _, h := range r.Holds {
		if h.Amount < 0 || h.Amount > left {
			return errLedger
		}
		left -= h.Amount
	}
	if left != 0 {
		return errLedger
	}
	// No dispatch token survives a daemon restart. Never infer a refund.
	if b.Reserved != 0 {
		b.Sequence++
		b.Uncertain += b.Reserved
		b.Reserved = 0
		r.Holds = [proxypolicy.MaxInFlight]usdHold{}
	}
	return nil
}

func exhaustedMessage(b protocol.Balance) string {
	return fmt.Sprintf("Borrowing budget exhausted (%s / %s).\nRequest a new lease to continue.", b.Spent(), b.Limit)
}

// reserveUSD serializes the final price bound and durable debit, not preflight I/O.
func (e *QuotaEngine) reserveUSD(id string, plan proxypolicy.USDPlan) (usdHold, []byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.leases[id]
	if r == nil || r.State != protocol.LeaseActive || r.ExpiresAt != nil && !e.now().Before(*r.ExpiresAt) {
		return usdHold{}, nil, ErrLeaseNotActive
	}
	b := &r.Balance
	if e.usdBlocked || b.Version != protocol.USDVersion {
		return usdHold{}, nil, errLedger
	}
	if b.Exhausted() {
		return usdHold{}, nil, errors.New(exhaustedMessage(*b))
	}
	bound, err := plan.Bound(b.Available())
	if err != nil {
		return usdHold{}, nil, err
	}
	if bound.MaxCharge <= 0 || bound.MaxCharge > b.Available() {
		return usdHold{}, nil, errors.New("insufficient available borrowing budget")
	}
	for i, h := range r.Holds {
		if h.ID != 0 {
			continue
		}
		before := *r
		b.Sequence++
		hold := usdHold{b.Sequence, bound.MaxCharge}
		r.Holds[i] = hold
		b.Reserved += hold.Amount
		r.UpdatedAt = e.now().UTC()
		if err := e.persistLocked(); err != nil {
			*r = before
			e.usdBlocked = true
			return usdHold{}, nil, errLedger
		}
		return hold, bound.Body, nil
	}
	return usdHold{}, nil, errors.New("too many pending USD requests")
}

// A nil usage means the provider may have billed the entire reservation.
// Only a proven pre-dispatch failure may supply an explicit zero charge.
func (e *QuotaEngine) settleUSD(id string, h usdHold, u *proxypolicy.USDUsage) error {
	e.mu.Lock()
	var tr *QuotaTransition
	defer func() {
		cb := e.onChange
		e.mu.Unlock()
		if tr != nil && cb != nil {
			cb(*tr)
		}
	}()
	r := e.leases[id]
	if r == nil || h.ID == 0 {
		return ErrLeaseNotFound
	}
	for i, cur := range r.Holds {
		if cur != h {
			continue
		}
		b := &r.Balance
		r.Holds[i] = usdHold{}
		b.Reserved -= h.Amount
		b.Sequence++
		r.UpdatedAt = e.now().UTC()
		if u == nil || u.Charge < 0 || u.Charge > math.MaxInt64-b.Spent() || u.Input < 0 || u.Output < 0 {
			b.Uncertain += h.Amount
		} else {
			if u.Confirmed {
				b.Confirmed += u.Charge
			} else {
				b.Calculated += u.Charge
			}
			r.UsedUSD = b.Spent().Float64()
			r.UsedInputTokens += u.Input
			r.UsedOutputTokens += u.Output
			if u.Charge > h.Amount {
				e.usdBlocked = true
			}
			if (b.Exhausted() || u.Charge > h.Amount) && !r.IsTerminal() {
				reason := exhaustedMessage(*b)
				if u.Charge > h.Amount {
					reason = "Provider charge exceeded its reserved upper bound. USD lending suspended."
				}
				t := e.expireLeaseLocked(r, r.UpdatedAt, reason)
				tr = &t
			}
		}
		if err := e.persistLocked(); err != nil {
			e.usdBlocked = true
			return errLedger
		}
		if e.usdBlocked {
			return errLedger
		}
		return nil
	}
	return errors.New("reservation already settled or unknown")
}
