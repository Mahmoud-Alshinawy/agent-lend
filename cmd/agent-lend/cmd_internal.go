package main

import (
	"context"

	"github.com/agent-lend/agent-lend/internal/lender"
)

func cmdAgyHook(ctx context.Context, a *app, _ []string) error {
	return lender.HandleAgyHookCommand(ctx, a.in, a.out)
}

func cmdMCPBridge(ctx context.Context, a *app, _ []string) error {
	return lender.RunMCPBridge(ctx, a.in, a.out)
}
