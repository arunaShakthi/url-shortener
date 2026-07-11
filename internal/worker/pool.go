package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type Click struct {
	ShortCode string
	ClickedAt time.Time
	Referrer  string
	UserAgent string
	IPHash    string
}

type ClickWriter interface {
	WriteClicks(ctx context.Context, clicks []Click) error
}

type AnalyticsPool struct {
	writer        ClickWriter
	queue         chan Click
	batchSize     int
	flushInterval time.Duration
	wg            sync.WaitGroup
	ctx           context.Context
	cancel        context.CancelFunc
}

func NewAnalyticsPool(writer ClickWriter, queueSize int, batchSize int, flushInterval time.Duration) *AnalyticsPool {
	ctx, cancel := context.WithCancel(context.Background())
	return &AnalyticsPool{
		writer:        writer,
		queue:         make(chan Click, queueSize),
		batchSize:     batchSize,
		flushInterval: flushInterval,
		ctx:           ctx,
		cancel:        cancel,
	}
}

func (p *AnalyticsPool) Start() {
	p.wg.Add(1)
	go p.workerLoop()
}

func (p *AnalyticsPool) QueueClick(click Click) bool {
	select {
	case p.queue <- click:
		return true
	default:
		slog.Error("Analytics queue is full, dropping click event", "short_code", click.ShortCode)
		return false
	}
}

func (p *AnalyticsPool) workerLoop() {
	defer p.wg.Done()

	batch := make([]Click, 0, p.batchSize)
	ticker := time.NewTicker(p.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case click, ok := <-p.queue:
			if !ok {
				// Channel closed, flush remaining batch and exit
				if len(batch) > 0 {
					p.flushBatch(batch)
				}
				return
			}
			batch = append(batch, click)
			if len(batch) >= p.batchSize {
				p.flushBatch(batch)
				batch = make([]Click, 0, p.batchSize)
				// Reset ticker to prevent immediate double flush
				ticker.Reset(p.flushInterval)
			}

		case <-ticker.C:
			if len(batch) > 0 {
				p.flushBatch(batch)
				batch = make([]Click, 0, p.batchSize)
			}
		}
	}
}

func (p *AnalyticsPool) flushBatch(batch []Click) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := p.writer.WriteClicks(ctx, batch)
	if err != nil {
		slog.Error("Failed to bulk insert click analytics", "error", err, "batch_size", len(batch))
		return
	}

	slog.Debug("Successfully flushed click analytics batch", "size", len(batch))
}

func (p *AnalyticsPool) Stop() {
	// Close channel to prevent new writes
	close(p.queue)
	// Wait for worker loop to drain queue and write remaining entries
	p.wg.Wait()
	p.cancel()
	slog.Info("Analytics pool stopped gracefully")
}
