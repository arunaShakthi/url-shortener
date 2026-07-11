package cache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryCacheLifecycle(t *testing.T) {
	c := NewMemoryCache()
	ctx := context.Background()

	// 1. Get empty key
	val, err := c.Get(ctx, "non_existent")
	assert.ErrorIs(t, err, ErrCacheMiss)
	assert.Empty(t, val)

	// 2. Set key with infinite TTL
	err = c.Set(ctx, "key1", "value1", 0)
	require.NoError(t, err)

	val, err = c.Get(ctx, "key1")
	require.NoError(t, err)
	assert.Equal(t, "value1", val)

	// 3. Delete key
	err = c.Delete(ctx, "key1")
	require.NoError(t, err)

	val, err = c.Get(ctx, "key1")
	assert.ErrorIs(t, err, ErrCacheMiss)

	// 4. Set key with short TTL and check expiration
	err = c.Set(ctx, "key2", "value2", 10*time.Millisecond)
	require.NoError(t, err)

	val, err = c.Get(ctx, "key2")
	require.NoError(t, err)
	assert.Equal(t, "value2", val)

	// Wait for key to expire
	time.Sleep(15 * time.Millisecond)

	val, err = c.Get(ctx, "key2")
	assert.ErrorIs(t, err, ErrCacheMiss)
}
