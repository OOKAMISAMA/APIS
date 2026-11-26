package client

import (
	"math/rand/v2"
	"sync"
	"time"
)

// Backoff implements capped exponential backoff with symmetric random jitter.
// With default settings (base=1s, max=30s, jitter=0.20), the unjittered
// progression is 1s -> 2s -> 4s -> 8s -> 16s -> 30s (capped), with ±20% jitter.
type Backoff struct {
	mu             sync.Mutex
	base           time.Duration
	max            time.Duration
	jitterFraction float64
	randFloat      func() float64
	attempt        int
}

// NewBackoff creates a Backoff generator. Passing nil for randFloat uses
// math/rand/v2.Float64.
func NewBackoff(base, max time.Duration, jitterFraction float64, randFloat func() float64) *Backoff {
	if base <= 0 {
		base = DefaultBackoffBase
	}
	if max <= 0 {
		max = DefaultBackoffMax
	}
	if max < base {
		max = base
	}
	if jitterFraction < 0 {
		jitterFraction = 0
	}
	if randFloat == nil {
		randFloat = rand.Float64
	}
	return &Backoff{
		base:           base,
		max:            max,
		jitterFraction: jitterFraction,
		randFloat:      randFloat,
	}
}

// Next computes the next backoff duration (including jitter) and advances the
// attempt counter.
func (b *Backoff) Next() time.Duration {
	b.mu.Lock()
	attempt := b.attempt
	b.attempt++
	b.mu.Unlock()

	delay := b.unjittered(attempt)
	if b.jitterFraction == 0 {
		return delay
	}

	// Map randFloat() in [0.0, 1.0) to [-jitterFraction, +jitterFraction).
	r := b.randFloat()
	if r < 0 {
		r = 0
	} else if r > 1 {
		r = 1
	}
	factor := 1.0 + (r*2.0-1.0)*b.jitterFraction
	jittered := time.Duration(float64(delay) * factor)
	if jittered < 0 {
		return 0
	}
	return jittered
}

// Reset resets the attempt counter back to 0 (typically after successful auth).
func (b *Backoff) Reset() {
	b.mu.Lock()
	b.attempt = 0
	b.mu.Unlock()
}

// Attempt returns the current attempt count.
func (b *Backoff) Attempt() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attempt
}

func (b *Backoff) unjittered(attempt int) time.Duration {
	delay := b.base
	for i := 0; i < attempt; i++ {
		if delay >= b.max/2 {
			return b.max
		}
		delay *= 2
	}
	if delay > b.max {
		return b.max
	}
	return delay
}
