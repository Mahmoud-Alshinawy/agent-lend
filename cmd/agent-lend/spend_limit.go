package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const missingUSD = "metered borrowing requires --usd (minimum $0.01), e.g. agent-lend borrow agy --usd 2"

func parseLeaseUSD(agent, mode, raw string, explicit map[string]bool) (float64, proxypolicy.USD, error) {
	if protocol.UsesUSD(agent, mode) {
		for _, name := range []string{"5h", "weekly", "tokens", "turns", "allow-rollover"} {
			if explicit[name] {
				return 0, 0, usagef("%s uses --usd and does not accept --%s", agent, name)
			}
		}
		if !explicit["usd"] {
			return 0, 0, nil
		}
		amount, err := proxypolicy.ParseBudget(raw)
		if err != nil {
			return 0, 0, usagef("%v", err)
		}
		return amount.Float64(), amount, nil
	}
	if !explicit["usd"] {
		return 0, 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, 0, usagef("--usd requires a finite amount")
	}
	return v, 0, nil
}

func (a *app) pickUSD(req *protocol.LeaseRequest) error {
	if req.Budget != 0 {
		return nil
	}
	if a.in == os.Stdin && !a.canUseRawPicker() {
		return errors.New(missingUSD)
	}
	options := []string{"$0.50", "$1.00", "$2.00", "$5.00", "$10.00", "Custom amount"}
	idx, err := a.pick("Select borrowing budget", "Pick a budget", options, 2)
	if err != nil {
		return fmt.Errorf("%s: %w", missingUSD, err)
	}
	raw := strings.TrimPrefix(options[idx], "$")
	if idx == len(options)-1 {
		raw, err = a.prompt("Budget in USD (e.g. 2.50)", "")
		if err != nil {
			return err
		}
	}
	req.Budget, err = proxypolicy.ParseBudget(raw)
	if err != nil {
		return err
	}
	req.MaxUSD = req.Budget.Float64()
	return nil
}

func (a *app) waitingForApproval(req protocol.LeaseRequest, name string) {
	if protocol.UsesUSD(req.Agent, req.Mode) {
		fmt.Fprintf(a.err, "Requesting %s of %s usage from %s...\nWaiting for approval...\n", req.Budget, sanitizeMenuText(borrowProviderLabel(req.Provider)), sanitizeMenuText(name))
		return
	}
	if req.Agent == openCodeGo {
		fmt.Fprintf(a.err, "Waiting for %s to approve the OpenCode Go subscription lease...\n", sanitizeMenuText(name))
		return
	}
	fmt.Fprintf(a.err, "Waiting for %s to approve the %s lease...\n", sanitizeMenuText(name), canonicalAgent(req.Agent))
}
