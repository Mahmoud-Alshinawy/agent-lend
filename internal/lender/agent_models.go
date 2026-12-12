package lender

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// modelProbeTimeout bounds reading an agent's model groups on the lease path.
const modelProbeTimeout = 45 * time.Second

// modelAllowed reports whether model is a safe name the allow-list (empty
// means any) permits.
func modelAllowed(allowed []string, model string) bool {
	model = strings.TrimSpace(model)
	if !isSafeModelName(model) {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), model) {
			return true
		}
	}
	return false
}

// groupHeadroom is how many percentage points a model group can still lend:
// room below the reserve in its 5h window and below 100% in its weekly
// window, whichever is smaller (the same rule as noQuotaReason). A group
// with no reading at all has no known room. When there's no room, freesAt is
// when the blocking window(s) reset, or zero if unknown.
func groupHeadroom(g adapters.ModelGroup, reservePct int) (room float64, ok bool, freesAt time.Time) {
	if g.FiveHourUsedPct == nil && g.SevenDayUsedPct == nil {
		return 0, false, time.Time{}
	}
	room = 100
	var blocked []*int64
	if p := g.FiveHourUsedPct; p != nil {
		r := float64(100-reservePct) - *p
		room = min(room, r)
		if r <= 1e-9 {
			blocked = append(blocked, g.FiveHourResetsAt)
		}
	}
	if p := g.SevenDayUsedPct; p != nil {
		r := 100 - *p
		room = min(room, r)
		if r <= 1e-9 {
			blocked = append(blocked, g.SevenDayResetsAt)
		}
	}
	if len(blocked) == 0 {
		return room, true, time.Time{}
	}
	// Room returns only once every blocking window has reset.
	for _, ts := range blocked {
		if ts == nil || *ts <= 0 {
			return room, false, time.Time{}
		}
		if t := time.Unix(*ts, 0).UTC(); t.After(freesAt) {
			freesAt = t
		}
	}
	return room, false, freesAt
}

// modelChoice is the result of filtering an agent's model groups.
type modelChoice struct {
	// Models have quota room and are allowed, most headroom first, capped at
	// protocol.MaxLendableAgents. Models[0] is the default.
	Models []protocol.LendableModel
	// Considered is true when at least one allowed model was found, so an
	// empty Models means "out of quota" rather than "nothing to offer".
	Considered bool
	// FreesAt is the earliest time an exhausted group gets room again (zero
	// when unknown or when Models is not empty).
	FreesAt time.Time
}

// lendableModels picks the models that can be lent right now.
func lendableModels(groups []adapters.ModelGroup, reservePct int, allowed []string) modelChoice {
	type ranked struct {
		g    adapters.ModelGroup
		ids  []string
		room float64
	}
	var ok []ranked
	var c modelChoice
	for _, g := range groups {
		var ids []string
		for _, id := range g.Models {
			if modelAllowed(allowed, id) && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		c.Considered = true
		room, has, freesAt := groupHeadroom(g, reservePct)
		if !has {
			if !freesAt.IsZero() && (c.FreesAt.IsZero() || freesAt.Before(c.FreesAt)) {
				c.FreesAt = freesAt
			}
			continue
		}
		ok = append(ok, ranked{g: g, ids: ids, room: room})
	}
	slices.SortStableFunc(ok, func(a, b ranked) int {
		switch {
		case a.room > b.room:
			return -1
		case a.room < b.room:
			return 1
		}
		return 0
	})
	for _, r := range ok {
		for _, id := range r.ids {
			if len(c.Models) == protocol.MaxLendableAgents {
				break
			}
			c.Models = append(c.Models, protocol.LendableModel{
				ID:          id,
				Group:       cleanLabel(r.g.Name),
				FiveHourPct: r.g.FiveHourUsedPct,
				WeeklyPct:   r.g.SevenDayUsedPct,
			})
		}
	}
	if len(c.Models) > 0 {
		c.FreesAt = time.Time{}
	}
	return c
}

// noModelQuotaReason is the refusal when no model group has room.
func noModelQuotaReason(freesAt time.Time) (string, *time.Time) {
	return "Lender has no quota to lend for any model until " + clockTime(freesAt) + ".", timePtr(freesAt)
}

// cleanLabel keeps a lender-side label printable and short.
func cleanLabel(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s))
	if utf8.RuneCountInString(s) > protocol.MaxLendableStringRunes {
		s = string([]rune(s)[:protocol.MaxLendableStringRunes])
	}
	return s
}

// chooseLeaseModel checks the model for a lease of an agent whose quota is
// per model group. With no requested model it picks the default (most
// headroom); with one it checks the model is allowed and its group has room.
// A non-empty reason refuses the lease.
func chooseLeaseModel(ctx context.Context, q *QuotaEngine, ad adapters.Adapter, lister adapters.ModelLister, allowed []string, requested string) (model, reason string, resetsAt *time.Time) {
	requested = strings.TrimSpace(requested)
	if requested != "" && !modelAllowed(allowed, requested) {
		return "", fmt.Sprintf("model %q is not allowed by the lender", requested), nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, modelProbeTimeout)
	defer cancel()
	groups, err := lister.ModelGroups(probeCtx)
	if err != nil {
		return "", fmt.Sprintf("Lender couldn't read its %s quota to check the reserve: %v", ad.Name(), err), nil
	}
	if requested == "" {
		c := lendableModels(groups, q.ReservePct(), allowed)
		if len(c.Models) > 0 {
			return c.Models[0].ID, "", nil
		}
		if !c.Considered {
			// No allowed model is in a known group: leave the choice to the
			// agent and check its overall quota as before.
			reason, resetsAt := adapterNoQuotaReason(ctx, q, ad, "")
			return "", reason, resetsAt
		}
		reason, resetsAt := noModelQuotaReason(c.FreesAt)
		return "", reason, resetsAt
	}
	for _, g := range groups {
		if !slices.ContainsFunc(g.Models, func(id string) bool { return strings.EqualFold(id, requested) }) {
			continue
		}
		if _, has, freesAt := groupHeadroom(g, q.ReservePct()); !has {
			return "", fmt.Sprintf("Lender has no quota to lend for %s until %s.", requested, clockTime(freesAt)), timePtr(freesAt)
		}
		return requested, "", nil
	}
	// A model agy didn't list: check the overall quota, as before.
	reason, resetsAt = adapterNoQuotaReason(ctx, q, ad, requested)
	return requested, reason, resetsAt
}
