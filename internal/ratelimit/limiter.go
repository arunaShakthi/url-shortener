package ratelimit

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed rate_limiter.lua
var rateLimiterLua string

type RateLimiter interface {
	Allow(ctx context.Context, key string, limit int, burst int) (bool, time.Duration, error)
}

type RedisRateLimiter struct {
	client    *redis.Client
	scriptSHA string
}

func NewRedisRateLimiter(ctx context.Context, client *redis.Client) (*RedisRateLimiter, error) {
	// Pre-load Lua script to optimize Redis performance
	sha, err := client.ScriptLoad(ctx, rateLimiterLua).Result()
	if err != nil {
		return nil, fmt.Errorf("failed to load rate limiter lua script: %w", err)
	}

	return &RedisRateLimiter{
		client:    client,
		scriptSHA: sha,
	}, nil
}

func (r *RedisRateLimiter) Allow(ctx context.Context, key string, limit int, burst int) (bool, time.Duration, error) {
	// Limit is requests per minute.
	// Refill rate is limit / 60000.0 tokens per millisecond.
	refillRate := float64(limit) / 60000.0
	now := time.Now().UnixNano() / int64(time.Millisecond)
	requested := 1
	ttl := 120 // Key TTL in seconds

	redisKey := fmt.Sprintf("rate_limit:%s", key)

	// Run script
	res, err := r.client.EvalSha(ctx, r.scriptSHA, []string{redisKey}, burst, refillRate, now, requested, ttl).Result()
	if err != nil {
		// Fallback to evaluating script directly if SHA is missing/evicted
		res, err = r.client.Eval(ctx, rateLimiterLua, []string{redisKey}, burst, refillRate, now, requested, ttl).Result()
		if err != nil {
			return false, 0, fmt.Errorf("eval script error: %w", err)
		}
	}

	results, ok := res.([]interface{})
	if !ok || len(results) < 2 {
		return false, 0, fmt.Errorf("unexpected rate limiter script response format: %v", res)
	}

	allowed, ok1 := results[0].(int64)
	waitMs, ok2 := results[1].(int64)
	if !ok1 || !ok2 {
		return false, 0, fmt.Errorf("unexpected value types in script response: %T, %T", results[0], results[1])
	}

	if allowed == 1 {
		return true, 0, nil
	}

	return false, time.Duration(waitMs) * time.Millisecond, nil
}

// MemoryRateLimiter is an in-memory implementation of RateLimiter for unit testing
type MemoryRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	clock   func() time.Time
}

type tokenBucket struct {
	tokens      float64
	lastUpdated time.Time
}

func NewMemoryRateLimiter(clock func() time.Time) *MemoryRateLimiter {
	if clock == nil {
		clock = time.Now
	}
	return &MemoryRateLimiter{
		buckets: make(map[string]*tokenBucket),
		clock:   clock,
	}
}

func (m *MemoryRateLimiter) Allow(ctx context.Context, key string, limit int, burst int) (bool, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	bucket, ok := m.buckets[key]
	now := m.clock()

	refillRate := float64(limit) / 60.0 // tokens per second
	capacity := float64(burst)

	if !ok {
		bucket = &tokenBucket{
			tokens:      capacity,
			lastUpdated: now,
		}
		m.buckets[key] = bucket
	} else {
		elapsed := now.Sub(bucket.lastUpdated).Seconds()
		if elapsed > 0 {
			bucket.tokens = bucket.tokens + (elapsed * refillRate)
			if bucket.tokens > capacity {
				bucket.tokens = capacity
			}
			bucket.lastUpdated = now
		}
	}

	if bucket.tokens >= 1 {
		bucket.tokens -= 1
		return true, 0, nil
	}

	needed := 1.0 - bucket.tokens
	waitSecs := needed / refillRate
	return false, time.Duration(waitSecs * float64(time.Second)), nil
}
