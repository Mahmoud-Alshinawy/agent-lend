package protocol

import (
	"bytes"
	"testing"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestOpenCodeGoSubscriptionLease(t *testing.T) {
	req := LeaseRequest{
		RequestID: "go-1", Agent: AgentOpenCodeGo, Provider: proxypolicy.OpenCodeGoProvider,
		Mode: ModeProxy, FiveHourPct: 10, WeeklyPct: 5,
	}
	var buf bytes.Buffer
	codec := NewControlCodec(&buf)
	if err := codec.WriteMessage(MsgLeaseRequest, req.RequestID, req); err != nil {
		t.Fatal(err)
	}
	env, err := codec.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodePayload[LeaseRequest](env)
	if err != nil || got != req {
		t.Fatalf("subscription request = %+v, err = %v", got, err)
	}
	if got.Agent != "opencode-go" || got.Provider != "opencode-go" || UsesUSD(got.Agent, got.Mode) {
		t.Fatalf("incorrect subscription wire identity: %+v", got)
	}

	paid := LeaseRequest{Agent: "opencode", Provider: "openai", Mode: ModeProxy, USDVersion: USDVersion, Budget: proxypolicy.Cent, MaxUSD: 0.01}
	if !UsesUSD(paid.Agent, paid.Mode) || paid.ValidateUSD() != nil {
		t.Fatal("OpenCode API-key lease should still use USD")
	}
	goAgent, goProvider := paid, paid
	goAgent.Agent = AgentOpenCodeGo
	goProvider.Provider = proxypolicy.OpenCodeGoProvider
	for _, req := range []LeaseRequest{goAgent, goProvider} {
		if err := req.ValidateUSD(); err == nil {
			t.Errorf("accepted a USD budget with agent %q and provider %q", req.Agent, req.Provider)
		}
	}
}
