package catalog

import (
	"errors"
	"time"
)

// InvocationPolicy is captured with the requested model, including across fallback
// routes. Zero fields inherit defaults; StreamKeepalive uses the HTTP protocol
// default. Negative fields are invalid.
type InvocationPolicy struct {
	MaxAttempts       int
	BaseRetryDelay    time.Duration
	MaxRetryDelay     time.Duration
	RequestTimeout    time.Duration
	FirstEventTimeout time.Duration
	StreamIdleTimeout time.Duration
	// StreamKeepalive is an HTTP override; zero inherits the protocol default.
	StreamKeepalive     time.Duration
	FinalizationTimeout time.Duration
	CacheTTL            time.Duration
	CacheTimeout        time.Duration
	CacheFillWait       time.Duration
	MaxCacheEntryBytes  int
}

type CircuitPolicy struct {
	Failures int64
	Window   time.Duration
	Cooldown time.Duration
}

func DefaultInvocationPolicy() InvocationPolicy {
	return InvocationPolicy{MaxAttempts: 3, BaseRetryDelay: 100 * time.Millisecond, MaxRetryDelay: 2 * time.Second,
		RequestTimeout: 120 * time.Second, FirstEventTimeout: 30 * time.Second, StreamIdleTimeout: 60 * time.Second,
		FinalizationTimeout: 5 * time.Second, CacheTTL: 5 * time.Minute, CacheTimeout: 250 * time.Millisecond, CacheFillWait: 5 * time.Second, MaxCacheEntryBytes: 8 << 20}
}
func DefaultCircuitPolicy() CircuitPolicy {
	return CircuitPolicy{Failures: 5, Window: 30 * time.Second, Cooldown: 15 * time.Second}
}

func (p InvocationPolicy) WithDefaults(d InvocationPolicy) InvocationPolicy {
	if p.MaxAttempts == 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.BaseRetryDelay == 0 {
		p.BaseRetryDelay = d.BaseRetryDelay
	}
	if p.MaxRetryDelay == 0 {
		p.MaxRetryDelay = d.MaxRetryDelay
	}
	if p.RequestTimeout == 0 {
		p.RequestTimeout = d.RequestTimeout
	}
	if p.FirstEventTimeout == 0 {
		p.FirstEventTimeout = d.FirstEventTimeout
	}
	if p.StreamIdleTimeout == 0 {
		p.StreamIdleTimeout = d.StreamIdleTimeout
	}
	if p.StreamKeepalive == 0 {
		p.StreamKeepalive = d.StreamKeepalive
	}
	if p.FinalizationTimeout == 0 {
		p.FinalizationTimeout = d.FinalizationTimeout
	}
	if p.CacheTTL == 0 {
		p.CacheTTL = d.CacheTTL
	}
	if p.CacheTimeout == 0 {
		p.CacheTimeout = d.CacheTimeout
	}
	if p.CacheFillWait == 0 {
		p.CacheFillWait = d.CacheFillWait
	}
	if p.MaxCacheEntryBytes == 0 {
		p.MaxCacheEntryBytes = d.MaxCacheEntryBytes
	}
	return p
}
func (p InvocationPolicy) Validate() error {
	if p.MaxAttempts < 1 || p.MaxAttempts > 12 {
		return errors.New("max attempts must be between 1 and 12")
	}
	if p.BaseRetryDelay < 1 || p.MaxRetryDelay < p.BaseRetryDelay {
		return errors.New("retry delays must be positive and ordered")
	}
	if p.RequestTimeout < time.Millisecond || p.FirstEventTimeout < time.Millisecond || p.StreamIdleTimeout < time.Millisecond {
		return errors.New("request and stream timeouts must be at least one millisecond")
	}
	if p.FinalizationTimeout <= 0 || (p.StreamKeepalive != 0 && p.StreamKeepalive < time.Millisecond) {
		return errors.New("finalization timeout must be positive and explicit stream keepalive must be at least one millisecond")
	}
	if p.CacheTTL < 1 || p.CacheTimeout < 1 || p.CacheFillWait < 1 || p.MaxCacheEntryBytes < 1 {
		return errors.New("cache TTL, timeouts, and entry bound must be positive")
	}
	return nil
}
func (p CircuitPolicy) WithDefaults(d CircuitPolicy) CircuitPolicy {
	if p.Failures == 0 {
		p.Failures = d.Failures
	}
	if p.Window == 0 {
		p.Window = d.Window
	}
	if p.Cooldown == 0 {
		p.Cooldown = d.Cooldown
	}
	return p
}
func (p CircuitPolicy) Validate() error {
	if p.Failures < 1 || p.Window < p.Cooldown || p.Cooldown < time.Second {
		return errors.New("circuit settings must be positive and the failure window must cover cooldown of at least one second")
	}
	return nil
}
