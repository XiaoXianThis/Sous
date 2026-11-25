package workquota

import (
	"net/http"
	"testing"
	"time"
)

var start = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func TestCooldownDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		reset        time.Time
		want         time.Duration
	}{
		{name: "seconds", header: " 120 ", want: 2 * time.Minute},
		{name: "zero seconds", header: "0"},
		{name: "HTTP date", header: start.Add(3 * time.Minute).Format(http.TimeFormat), want: 3 * time.Minute},
		{name: "long reset", reset: start.Add(24 * time.Hour), want: 24 * time.Hour},
		{name: "longer explicit reset", header: "120", reset: start.Add(2 * time.Hour), want: 2 * time.Hour},
		{name: "long retry header", header: "7200", want: 2 * time.Hour},
		{name: "expired reset", reset: start.Add(-time.Hour), want: time.Minute},
		{name: "past HTTP date", header: start.Add(-time.Second).Format(http.TimeFormat), want: time.Minute},
		{name: "negative retry", header: "-20", want: time.Minute},
		{name: "overflowing retry", header: "999999999999999999", want: time.Minute},
		{name: "invalid retry", header: "rate_limit", want: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPool(DefaultKeyLimit)
			if !p.Observe(start, Observation{Outcome: RateLimited, RetryAfter: tc.header, ResetAt: tc.reset}) {
				t.Fatal("verified rate limit was ignored")
			}
			if want := start.Add(tc.want); !p.CooldownUntil.Equal(want) || !p.RetryAt(want).IsZero() {
				t.Fatalf("cooldown = %v, want %v with the exact deadline runnable", p.CooldownUntil, want)
			}
			if p.EffectiveLimit != 2 || p.Epoch != 1 {
				t.Fatalf("pool after first throttle = %+v", p)
			}
		})
	}
}

func TestThrottleBackoffAndRecovery(t *testing.T) {
	now := start
	p := NewPool(9)
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		obs := Observation{Outcome: RateLimited, Epoch: p.Epoch, ObservedAt: now}
		p.Observe(now, obs)
		wantLimit := max(1, 9>>(i+1))
		if p.Epoch != uint64(i+1) || p.EffectiveLimit != wantLimit || p.CooldownUntil.Sub(now) != wait {
			t.Fatalf("cooldown %d = %+v, want effective %d and wait %v", i, p, wantLimit, wait)
		}
		if p.Observe(now.Add(wait/2), obs) {
			t.Fatal("duplicate throttle restarted cooldown")
		}
		now = p.CooldownUntil
		if p.Observe(now, obs) {
			t.Fatal("expired generation was reopened by a late throttle")
		}
	}
	for range successesPerIncrease - 1 {
		p.Observe(now, Observation{Outcome: ModelSuccess, Epoch: p.Epoch})
	}
	if p.EffectiveLimit != 1 || p.BackoffStep != maxBackoffStep || p.SuccessStreak != 4 {
		t.Fatalf("grew before five successes: %+v", p)
	}
	p.Observe(now, Observation{Outcome: ModelSuccess, Epoch: p.Epoch})
	if p.EffectiveLimit != 2 || p.BackoffStep != 0 || p.SuccessStreak != 0 {
		t.Fatalf("fifth success did not recover a slot and reset backoff: %+v", p)
	}
	for range 50 {
		p.Observe(now, Observation{Outcome: ModelSuccess, Epoch: p.Epoch})
	}
	if p.EffectiveLimit != 9 || p.SuccessStreak != 0 {
		t.Fatalf("recovery did not stop at the configured limit: %+v", p)
	}
	p.Observe(now, Observation{Outcome: RateLimited, Epoch: p.Epoch})
	if p.CooldownUntil.Sub(now) != time.Minute {
		t.Fatalf("backoff did not restart at one minute: %+v", p)
	}
}

func TestCooldownExtensionAndOutcomes(t *testing.T) {
	p := NewPool(8)
	p.Observe(start, Observation{Outcome: RateLimited, ObservedAt: start, RetryAfter: "120"})
	for _, obs := range []Observation{
		{Outcome: RateLimited, ObservedAt: start, RetryAfter: "30"},
		{Outcome: RateLimited, ObservedAt: start, RetryAfter: "120"},
		{Outcome: RateLimited, Epoch: p.Epoch, ResetAt: start.Add(24 * time.Hour)},
		{Outcome: ModelSuccess, Epoch: p.Epoch},
		{Outcome: ModelSuccess, Epoch: p.Epoch - 1},
		{Outcome: Uncounted, Epoch: p.Epoch, ResetAt: start.Add(24 * time.Hour)},
	} {
		before := p
		if p.Observe(start.Add(time.Second), obs) || p != before {
			t.Fatalf("ignored observation changed the pool: %+v -> %+v (obs %+v)", before, p, obs)
		}
	}
	want := start.Add(time.Hour)
	if !p.Observe(start.Add(time.Second), Observation{Outcome: RateLimited, ResetAt: want}) || !p.CooldownUntil.Equal(want) || p.EffectiveLimit != 4 || p.Epoch != 1 {
		t.Fatalf("later trusted reset should extend but not reduce capacity again: %+v", p)
	}
	if p.Observe(want, Observation{Outcome: ModelSuccess, Epoch: 0}) {
		t.Fatal("accepted the previous generation's success after cooldown")
	}
	p.Observe(want, Observation{Outcome: ModelSuccess, Epoch: 1})
	p.Observe(want, Observation{Outcome: Uncounted, Epoch: 1})
	if p.SuccessStreak != 1 {
		t.Fatal("non-quota error changed the success streak")
	}
	p.Observe(want, Observation{Outcome: RateLimited, Epoch: 1})
	if p.SuccessStreak != 0 || p.EffectiveLimit != 2 {
		t.Fatalf("new generation did not reset health and halve once: %+v", p)
	}
}

func TestDefaultLimitsAndConfiguration(t *testing.T) {
	key, account := NewPool(DefaultKeyLimit), NewPool(DefaultAccountLimit)
	if key.ConfiguredLimit != 4 || key.EffectiveLimit != 4 || account.ConfiguredLimit != 2 || account.EffectiveLimit != 2 {
		t.Fatalf("initial pools: %+v / %+v", key, account)
	}
	p := key
	p.SetLimit(8)
	if p.ConfiguredLimit != 8 || p.EffectiveLimit != 4 {
		t.Fatalf("raising a ceiling granted unearned effective capacity: %+v", p)
	}
	p.Observe(start, Observation{Outcome: RateLimited})
	until := p.CooldownUntil
	p.SetLimit(1)
	if p.ConfiguredLimit != 1 || p.EffectiveLimit != 1 || p.CooldownUntil != until {
		t.Fatalf("lower configuration did not clamp the effective limit: %+v", p)
	}
	p.SetLimit(8)
	if p.ConfiguredLimit != 8 || p.EffectiveLimit != 1 || p.CooldownUntil != until {
		t.Fatalf("configuration lifted an active penalty: %+v", p)
	}
}
