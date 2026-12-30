package catalog

import (
	"testing"
	"time"
)

func TestInvocationAndCircuitPoliciesValidateAndInherit(t *testing.T) {
	defaults := DefaultInvocationPolicy()
	if got := (InvocationPolicy{MaxAttempts: 1}).WithDefaults(defaults); got.MaxAttempts != 1 || got.RequestTimeout != 120*time.Second || got.CacheTTL != 5*time.Minute || got.FinalizationTimeout != 5*time.Second || got.StreamKeepalive != 0 {
		t.Fatalf("defaults: %+v", got)
	}
	for _, p := range []InvocationPolicy{{MaxAttempts: -1}, {MaxAttempts: 13}, {BaseRetryDelay: -1}, {MaxRetryDelay: time.Nanosecond}, {RequestTimeout: -1}, {FirstEventTimeout: time.Nanosecond}, {StreamIdleTimeout: -1}, {StreamKeepalive: -1}, {StreamKeepalive: time.Nanosecond}, {FinalizationTimeout: -1}, {FinalizationTimeout: time.Nanosecond}, {CacheTTL: -1}, {CacheTimeout: -1}, {CacheFillWait: -1}, {MaxCacheEntryBytes: -1}} {
		if err := p.WithDefaults(defaults).Validate(); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	for _, p := range []CircuitPolicy{{Failures: -1}, {Window: time.Second}, {Cooldown: time.Millisecond}} {
		if err := p.WithDefaults(DefaultCircuitPolicy()).Validate(); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	if err := (CircuitPolicy{}).WithDefaults(DefaultCircuitPolicy()).Validate(); err != nil {
		t.Fatal(err)
	}
}
