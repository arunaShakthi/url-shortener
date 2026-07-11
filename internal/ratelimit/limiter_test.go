package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryRateLimiter(t *testing.T) {
	// Start with a mock clock at fixed timestamp
	mockTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		return mockTime
	}

	// Rate limiter: 2 requests per minute (refill rate: 2/60 = 0.0333/sec), burst capacity: 2
	rl := NewMemoryRateLimiter(clock)
	ctx := context.Background()

	// 1. Initial burst capacity
	allowed, wait, err := rl.Allow(ctx, "client-1", 2, 2)
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Zero(t, wait)

	allowed, wait, err = rl.Allow(ctx, "client-1", 2, 2)
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Zero(t, wait)

	// 2. Rejection once bucket is empty
	allowed, wait, err = rl.Allow(ctx, "client-1", 2, 2)
	require.NoError(t, err)
	assert.False(t, allowed)
	// We need 1 token. With refill rate of 2 tokens per 60 seconds (1 token per 30 seconds),
	// wait time should be exactly 30 seconds.
	assert.InDelta(t, 30*time.Second, wait, float64(10*time.Millisecond))

	// 3. Isolated for another client
	allowed, wait, err = rl.Allow(ctx, "client-2", 2, 2)
	require.NoError(t, err)
	assert.True(t, allowed)

	// 4. Refill behavior after time progress
	// Advance clock by 15 seconds (should refill 0.5 tokens)
	mockTime = mockTime.Add(15 * time.Second)

	// Bucket now has 0.5 tokens. Still not enough for 1 token.
	allowed, wait, err = rl.Allow(ctx, "client-1", 2, 2)
	require.NoError(t, err)
	assert.False(t, allowed)
	// Needs 0.5 tokens, at 1 token/30 secs, wait time should be 15 seconds.
	assert.InDelta(t, 15*time.Second, wait, float64(100*time.Millisecond))

	// Advance clock by another 15 seconds (reaches 1.0 token total since last deduction)
	mockTime = mockTime.Add(15 * time.Second)

	allowed, wait, err = rl.Allow(ctx, "client-1", 2, 2)
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Zero(t, wait)
}
