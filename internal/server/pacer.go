package server

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

const (
	defaultJitterMin  = 2500 * time.Millisecond
	defaultJitterMax  = 6500 * time.Millisecond
	defaultPauseEvery = 15
	defaultPauseMin   = 10 * time.Second
	defaultPauseMax   = 18 * time.Second
)

// Pacer adds randomized human-like jitter and occasional longer pauses between
// live Walmart requests to avoid metronomic bot-timing signatures.
type Pacer struct {
	minDelay   time.Duration
	maxDelay   time.Duration
	pauseEvery int
	pauseMin   time.Duration
	pauseMax   time.Duration
	sleepFn    func(context.Context, time.Duration) error

	mu    sync.Mutex
	calls int
}

// NewDefaultPacer returns a Pacer tuned for Walmart's PerimeterX thresholds.
func NewDefaultPacer() *Pacer {
	return &Pacer{
		minDelay:   defaultJitterMin,
		maxDelay:   defaultJitterMax,
		pauseEvery: defaultPauseEvery,
		pauseMin:   defaultPauseMin,
		pauseMax:   defaultPauseMax,
		sleepFn:    sleepWithContext,
	}
}

// Wait delays before a live Walmart request (skipping the very first request).
func (p *Pacer) Wait(ctx context.Context) error {
	if p == nil {
		return nil
	}
	delay := p.nextDelay()
	if delay <= 0 {
		return nil
	}
	return p.sleepFn(ctx, delay)
}

func (p *Pacer) nextDelay() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls++
	if p.calls == 1 {
		return 0
	}
	if p.pauseEvery > 0 && p.calls%p.pauseEvery == 0 {
		return randomDuration(p.pauseMin, p.pauseMax)
	}
	return randomDuration(p.minDelay, p.maxDelay)
}

func randomDuration(min, max time.Duration) time.Duration {
	if max <= min {
		return min
	}
	return min + time.Duration(rand.Int64N(int64(max-min+1)))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
