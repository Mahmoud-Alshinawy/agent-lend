package main

import (
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestGeminiPickerSeparateModes(t *testing.T) {
	src := fakeSource{list: []protocol.LendableAgent{{Name: "agy", Available: true, USDVersion: 1, ProxyVersion: 1, ProxyProviders: []string{"gemini"}, Modes: []string{"proxy", "chat"}, Models: []protocol.LendableModel{{ID: "subscription-model"}}}}}
	for _, in := range []struct {
		input  string
		amount proxypolicy.USD
	}{{"1\n", 50 * proxypolicy.Cent}, {"2\n", proxypolicy.Dollar}, {"6\n2.50\n", 250 * proxypolicy.Cent}} {
		a, out := lineApp(in.input)
		req := protocol.LeaseRequest{Agent: "agy", Mode: "proxy"}
		if err := a.prepareLease(t.Context(), src, "p", &req, true, true); err != nil || req.Provider != "gemini" || req.RequestedModel != "" || req.Budget != in.amount || strings.Contains(out.String(), "5h") || !strings.Contains(out.String(), "Gemini Developer API") {
			t.Fatal(req, err, out.String())
		}
	}
	if len(src.list[0].Models) != 1 {
		t.Fatal("chat catalog modified")
	}
	a, _ := lineApp("")
	req := protocol.LeaseRequest{Agent: "agy", Mode: "chat"}
	if err := a.prepareLease(t.Context(), src, "p", &req, true, false); err != nil || req.RequestedModel != "subscription-model" || req.USDVersion != 0 {
		t.Fatal(req, err)
	}
	src.list[0].Modes = []string{"proxy"}
	if err := a.prepareLease(t.Context(), src, "p", &req, true, false); err == nil {
		t.Fatal("chat allowed on native-only lender")
	}
}

func TestGeminiConfigPrivacy(t *testing.T) {
	h := newHarness(t)
	secret := "fake-api-key-for-cli-test-123"
	if h.run(t, "", "config", "gemini", secret) == exitOK || strings.Contains(h.stderr.String(), secret) {
		t.Fatal("key accepted on command line or printed")
	}
	if err := h.paths.SaveGeminiKey([]byte(secret)); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--status", "--remove", "--status"} {
		if h.run(t, "", "config", "gemini", flag) != exitOK || strings.Contains(h.stdout.String()+h.stderr.String(), secret) {
			t.Fatal(flag)
		}
	}
}
