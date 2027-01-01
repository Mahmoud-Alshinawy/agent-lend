package main

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// The built-in prices expire. These tests should not.
func init() {
	proxypolicy.PriceClock = func() time.Time { return proxypolicy.BuiltInPricesExpire().AddDate(0, 0, -90) }
}
