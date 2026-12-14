package gateway

import (
	"sync"
	"time"
)

type breakerState int

const (
	stateClosed breakerState = iota
	stateOpen
)

// Breaker is a per-provider circuit breaker: closed → open after a number of
// consecutive failures, with exponential cooldown; once the cooldown expires a
// single half-open probe request is allowed.
type Breaker struct {
	mu           sync.Mutex
	threshold    int
	baseCooldown time.Duration
	maxCooldown  time.Duration

	state     breakerState
	probing   bool
	failures  int
	cooldown  time.Duration
	openUntil time.Time

	attempts    int64
	successes   int64
	failed      int64
	lastSuccess time.Time
	lastFailure time.Time
	lastError   string
	lastLatency time.Duration
}

func NewBreaker(threshold int, baseCooldown, maxCooldown time.Duration) *Breaker {
	if threshold < 1 {
		threshold = 1
	}
	if baseCooldown <= 0 {
		baseCooldown = 30 * time.Second
	}
	if maxCooldown < baseCooldown {
		maxCooldown = baseCooldown
	}
	return &Breaker{
		threshold:    threshold,
		baseCooldown: baseCooldown,
		maxCooldown:  maxCooldown,
		state:        stateClosed,
	}
}

// Allow reports whether a request may be sent to this provider now. When the
// circuit is open and its cooldown has expired, it reserves a single half-open
// probe slot.
func (b *Breaker) Allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == stateClosed {
		return true
	}
	if b.probing {
		return false
	}
	if now.Before(b.openUntil) {
		return false
	}
	b.probing = true
	return true
}

// Success records a successful chat attempt and closes the circuit.
func (b *Breaker) Success(now time.Time, latency time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.attempts++
	b.successes++
	b.state = stateClosed
	b.probing = false
	b.failures = 0
	b.cooldown = 0
	b.openUntil = time.Time{}
	b.lastSuccess = now
	b.lastLatency = latency
}

// Failure records a failed chat attempt and opens/reopens the circuit when
// needed. A 429 with Retry-After opens the circuit immediately for that period.
func (b *Breaker) Failure(now time.Time, err *AttemptError) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.attempts++
	b.failed++
	b.failures++
	b.lastFailure = now
	if err != nil {
		b.lastError = err.Error()
	}

	wasProbe := b.probing
	b.probing = false

	if err != nil && err.Status == 429 && err.RetryAfter > 0 {
		cd := err.RetryAfter
		if cd < 5*time.Second {
			cd = 5 * time.Second
		}
		if cd > b.maxCooldown {
			cd = b.maxCooldown
		}
		b.state = stateOpen
		b.cooldown = cd
		b.openUntil = now.Add(cd)
		return
	}

	if wasProbe {
		b.state = stateOpen
		b.cooldown = b.nextCooldownLocked()
		b.openUntil = now.Add(b.cooldown)
		return
	}

	switch b.state {
	case stateClosed:
		if b.failures >= b.threshold {
			b.state = stateOpen
			b.cooldown = b.nextCooldownLocked()
			b.openUntil = now.Add(b.cooldown)
		}
	case stateOpen:
		// Tried anyway because every circuit was open; extend the cooldown.
		b.cooldown = b.nextCooldownLocked()
		b.openUntil = now.Add(b.cooldown)
	}
}

// HealthOK is called by background probes. A reachable provider is considered
// recovered and its circuit is closed.
func (b *Breaker) HealthOK() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.state = stateClosed
	b.probing = false
	b.failures = 0
	b.cooldown = 0
	b.openUntil = time.Time{}
}

// HealthFail records a failed background probe. A failed health probe is a
// strong signal that the provider is down, so it opens the circuit immediately
// rather than waiting for chat traffic to hit the failure threshold.
func (b *Breaker) HealthFail(now time.Time, err string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures++
	b.lastFailure = now
	b.lastError = err
	b.probing = false

	if b.state == stateOpen {
		b.cooldown = b.nextCooldownLocked()
		b.openUntil = now.Add(b.cooldown)
		return
	}
	b.state = stateOpen
	b.cooldown = b.baseCooldown
	b.openUntil = now.Add(b.cooldown)
}

func (b *Breaker) nextCooldownLocked() time.Duration {
	if b.cooldown <= 0 {
		return b.baseCooldown
	}
	next := b.cooldown * 2
	if next > b.maxCooldown {
		next = b.maxCooldown
	}
	return next
}

// BreakerSnapshot is the public health/stat view of one provider.
type BreakerSnapshot struct {
	State               string     `json:"state"`
	Healthy             bool       `json:"healthy"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	Requests            int64      `json:"requests"`
	Successes           int64      `json:"successes"`
	Failures            int64      `json:"failures"`
	LastSuccess         *time.Time `json:"last_success,omitempty"`
	LastFailure         *time.Time `json:"last_failure,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	LastLatencyMS       int64      `json:"last_latency_ms,omitempty"`
}

func (b *Breaker) Snapshot(now time.Time) BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()

	s := BreakerSnapshot{
		ConsecutiveFailures: b.failures,
		Requests:            b.attempts,
		Successes:           b.successes,
		Failures:            b.failed,
		LastError:           b.lastError,
		LastLatencyMS:       b.lastLatency.Milliseconds(),
	}
	if !b.lastSuccess.IsZero() {
		t := b.lastSuccess
		s.LastSuccess = &t
	}
	if !b.lastFailure.IsZero() {
		t := b.lastFailure
		s.LastFailure = &t
	}
	switch {
	case b.state == stateClosed:
		s.State = "closed"
		s.Healthy = true
	case b.probing:
		s.State = "half-open"
		s.Healthy = false
	case now.Before(b.openUntil):
		s.State = "open"
		s.Healthy = false
		t := b.openUntil
		s.CooldownUntil = &t
	default:
		s.State = "half-open"
		s.Healthy = false
	}
	return s
}
