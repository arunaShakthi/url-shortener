package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type MockClickWriter struct {
	mu     sync.Mutex
	clicks []Click
}

func (m *MockClickWriter) WriteClicks(ctx context.Context, clicks []Click) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clicks = append(m.clicks, clicks...)
	return nil
}

func (m *MockClickWriter) GetClicks() []Click {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make([]Click, len(m.clicks))
	copy(copied, m.clicks)
	return copied
}

func TestAnalyticsPoolBatchSize(t *testing.T) {
	writer := &MockClickWriter{}
	// queueSize = 10, batchSize = 3, flushInterval = 10s (long so we test batch triggers)
	pool := NewAnalyticsPool(writer, 10, 3, 10*time.Second)
	pool.Start()

	// Enqueue 2 clicks, should NOT flush yet
	pool.QueueClick(Click{ShortCode: "code1"})
	pool.QueueClick(Click{ShortCode: "code2"})

	// Sleep slightly to ensure worker loop processes channel
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, writer.GetClicks())

	// Enqueue 3rd click, should trigger instant batch flush of size 3
	pool.QueueClick(Click{ShortCode: "code3"})

	time.Sleep(50 * time.Millisecond)
	clicks := writer.GetClicks()
	assert.Len(t, clicks, 3)
	assert.Equal(t, "code1", clicks[0].ShortCode)
	assert.Equal(t, "code2", clicks[1].ShortCode)
	assert.Equal(t, "code3", clicks[2].ShortCode)

	pool.Stop()
}

func TestAnalyticsPoolFlushInterval(t *testing.T) {
	writer := &MockClickWriter{}
	// queueSize = 10, batchSize = 5, flushInterval = 50ms
	pool := NewAnalyticsPool(writer, 10, 5, 50*time.Millisecond)
	pool.Start()

	pool.QueueClick(Click{ShortCode: "code1"})

	// Wait longer than flushInterval
	time.Sleep(100 * time.Millisecond)

	clicks := writer.GetClicks()
	assert.Len(t, clicks, 1)
	assert.Equal(t, "code1", clicks[0].ShortCode)

	pool.Stop()
}

func TestAnalyticsPoolGracefulStop(t *testing.T) {
	writer := &MockClickWriter{}
	// batchSize = 100, flushInterval = 10s
	pool := NewAnalyticsPool(writer, 10, 100, 10*time.Second)
	pool.Start()

	pool.QueueClick(Click{ShortCode: "code1"})
	pool.QueueClick(Click{ShortCode: "code2"})

	time.Sleep(10 * time.Millisecond)
	// Stop pool. It should drain the remaining 2 clicks and flush them
	pool.Stop()

	clicks := writer.GetClicks()
	assert.Len(t, clicks, 2)
}
