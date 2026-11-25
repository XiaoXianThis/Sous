// Package workquota implements the scheduling policy for pinned work pools.
// It does not resolve credentials, run prompts, or own persistent storage.
package workquota

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultKeyLimit     = 4
	DefaultAccountLimit = 2
	MaxBotLimit         = 10

	successesPerIncrease = 5
	maxBackoffStep       = 4
)

// Pool is the persisted capacity and health of one stable credential slot.
// Transitions must be applied atomically with the observation's deduplication.
// Epoch is stamped on work before it starts making model calls.
type Pool struct {
	ConfiguredLimit int
	EffectiveLimit  int
	CooldownUntil   time.Time
	Epoch           uint64
	BackoffStep     uint8
	SuccessStreak   uint8
}

// NewPool starts at its configured capacity. A nonpositive limit provides no
// capacity; callers should pass the appropriate default for a new pool.
func NewPool(limit int) Pool {
	return Pool{ConfiguredLimit: limit, EffectiveLimit: limit}
}

// SetLimit changes the ceiling, not pool health. Downward changes clamp
// effective capacity immediately; only real successes can increase it.
func (p *Pool) SetLimit(limit int) {
	p.ConfiguredLimit = limit
	p.EffectiveLimit = min(p.EffectiveLimit, limit)
}

type Outcome uint8

const (
	Uncounted    Outcome = iota // probes, metadata, non-quota failures, etc.
	ModelSuccess                // one verified completion of a real model work unit
	RateLimited                 // verified upstream or adapter rate limit
)

// Observation is classified and fenced by the caller. ObservedAt is the host's
// observation time, not a clock supplied by the agent. RetryAfter is the
// upstream header; ResetAt is an independently verified absolute reset.
type Observation struct {
	Outcome    Outcome
	Epoch      uint64
	ObservedAt time.Time
	RetryAfter string
	ResetAt    time.Time
}

// Observe applies a verified outcome and reports whether the pool changed.
// Pass the epoch from before the work ran, never the epoch at result delivery.
// The writer must also deduplicate the underlying model work unit.
func (p *Pool) Observe(now time.Time, obs Observation) bool {
	switch obs.Outcome {
	case RateLimited:
		return p.throttled(now, obs)
	case ModelSuccess:
		return p.succeeded(observedAt(now, obs.ObservedAt), obs.Epoch)
	default:
		return false
	}
}

// RetryAt is zero when the pool is not cooling down.
func (p Pool) RetryAt(now time.Time) time.Time {
	if now.Before(p.CooldownUntil) {
		return p.CooldownUntil
	}
	return time.Time{}
}

func (p *Pool) throttled(now time.Time, obs Observation) bool {
	if p.ConfiguredLimit < 1 {
		return false
	}
	observed := observedAt(now, obs.ObservedAt)
	until := RetryAfterAt(observed, obs.RetryAfter)
	if !obs.ResetAt.Before(observed) && obs.ResetAt.After(until) {
		until = obs.ResetAt
	}
	if !p.RetryAt(now).IsZero() {
		// In-flight requests may see the same throttle or a later reset.
		// Only the epoch that opened this cooldown can extend it.
		if p.Epoch > 0 && obs.Epoch == p.Epoch-1 && until.After(p.CooldownUntil) {
			p.CooldownUntil = until
			return true
		}
		return false
	}
	if obs.Epoch != p.Epoch || observed.Before(p.CooldownUntil) {
		return false
	}
	if until.IsZero() {
		step := min(p.BackoffStep, maxBackoffStep)
		until = observed.Add(min(time.Minute<<step, 15*time.Minute))
		p.BackoffStep = min(step+1, maxBackoffStep)
	}
	p.CooldownUntil = until
	p.EffectiveLimit = max(1, p.EffectiveLimit/2)
	p.Epoch++
	p.SuccessStreak = 0
	return true
}

func (p *Pool) succeeded(now time.Time, epoch uint64) bool {
	if epoch != p.Epoch || !p.RetryAt(now).IsZero() || p.ConfiguredLimit < 1 {
		return false
	}
	if p.EffectiveLimit >= p.ConfiguredLimit && p.BackoffStep == 0 {
		return false
	}
	p.SuccessStreak++
	if p.SuccessStreak >= successesPerIncrease {
		p.EffectiveLimit = min(p.ConfiguredLimit, p.EffectiveLimit+1)
		p.BackoffStep = 0
		p.SuccessStreak = 0
	}
	return true
}

func observedAt(now, at time.Time) time.Time {
	if at.IsZero() || at.After(now) {
		return now
	}
	return at
}

// RetryAfterAt resolves an upstream Retry-After against the time it arrived.
// Zero means absent or invalid; a zero-second header returns observed.
func RetryAfterAt(observed time.Time, header string) time.Time {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil && seconds <= math.MaxInt64/uint64(time.Second) {
		return observed.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(header); err == nil && date.After(observed) {
		return date
	}
	return time.Time{}
}
