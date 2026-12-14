package gateway

import (
	"strings"
	"testing"
	"time"
)

func TestBreakerStateMachine(t *testing.T) {
	b := NewBreaker(2, 30*time.Second, 2*time.Minute)
	now := time.Now()

	if !b.Allow(now) {
		t.Fatal("closed circuit should allow")
	}
	b.Failure(now, &AttemptError{Kind: "http", Status: 500, Message: "first"})
	if !b.Allow(now) {
		t.Fatal("one failure below threshold should still allow")
	}
	b.Failure(now, &AttemptError{Kind: "http", Status: 502, Message: "second"})
	if b.Allow(now) {
		t.Fatal("circuit should be open")
	}
	if b.Allow(now.Add(30*time.Second - time.Millisecond)) {
		t.Fatal("circuit should still be cooling down")
	}
	probeAt := now.Add(30 * time.Second)
	if !b.Allow(probeAt) {
		t.Fatal("half-open probe should be allowed")
	}
	if b.Allow(probeAt) {
		t.Fatal("only one half-open probe should be allowed at a time")
	}
	b.Success(probeAt, 12*time.Millisecond)
	if !b.Allow(probeAt) {
		t.Fatal("successful probe should close the circuit")
	}
	snap := b.Snapshot(probeAt)
	if snap.State != "closed" || !snap.Healthy || snap.Successes != 1 || snap.Failures != 2 {
		t.Fatalf("unexpected snapshot: %#v", snap)
	}
	if snap.LastError == "" {
		t.Fatal("last error should be preserved")
	}
}

func TestBreaker429WithRetryAfter(t *testing.T) {
	b := NewBreaker(3, 30*time.Second, 2*time.Minute)
	now := time.Now()
	if !b.Allow(now) {
		t.Fatal("should allow")
	}
	b.Failure(now, &AttemptError{Kind: "http", Status: 429, Message: "rate limited", RetryAfter: 10 * time.Second})
	if b.Allow(now.Add(time.Second)) {
		t.Fatal("429 Retry-After should open the circuit immediately")
	}
	if !b.Allow(now.Add(11 * time.Second)) {
		t.Fatal("circuit should half-open after Retry-After")
	}
}

func TestBreakerHealthProbeRecovery(t *testing.T) {
	b := NewBreaker(1, time.Minute, time.Minute)
	now := time.Now()
	if !b.Allow(now) {
		t.Fatal("should allow")
	}
	b.Failure(now, &AttemptError{Kind: "network", Message: "down"})
	if b.Allow(now) {
		t.Fatal("circuit should be open")
	}
	b.HealthOK()
	if !b.Allow(now) {
		t.Fatal("health probe success should close the circuit")
	}
	b.HealthFail(now, "still down")
	if b.Allow(now) {
		t.Fatal("health probe failure at threshold 1 should open the circuit")
	}
	snap := b.Snapshot(now)
	if snap.State != "open" || snap.LastError != "still down" {
		t.Fatalf("snapshot = %#v", snap)
	}
}

func TestCircuitOpensAfterProbeFailureAndBacksOff(t *testing.T) {
	b := NewBreaker(1, 10*time.Millisecond, time.Second)
	now := time.Now()
	if !b.Allow(now) {
		t.Fatal("should allow")
	}
	b.Failure(now, &AttemptError{Kind: "http", Status: 500, Message: "down"})
	probeAt := now.Add(11 * time.Millisecond)
	if !b.Allow(probeAt) {
		t.Fatal("probe should be allowed after cooldown")
	}
	b.Failure(probeAt, &AttemptError{Kind: "http", Status: 500, Message: "probe failed"})
	snap := b.Snapshot(probeAt.Add(time.Millisecond))
	if snap.State != "open" {
		t.Fatalf("state = %s", snap.State)
	}
	if !strings.Contains(snap.LastError, "probe failed") {
		t.Fatalf("last error = %q", snap.LastError)
	}
}

func TestHealthFailureOpensCircuitImmediately(t *testing.T) {
	b := NewBreaker(5, time.Minute, time.Minute)
	now := time.Now()
	if !b.Allow(now) {
		t.Fatal("should allow")
	}
	b.HealthFail(now, "health probe failed")
	if b.Allow(now) {
		t.Fatal("health probe failure should open the circuit regardless of threshold")
	}
	if snap := b.Snapshot(now); snap.State != "open" {
		t.Fatalf("state = %s", snap.State)
	}
}
