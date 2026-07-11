package idgen

import (
	"errors"
	"sync"
	"time"
)

const (
	// Custom epoch: 2026-01-01T00:00:00Z
	epoch int64 = 1767225600000

	workerIDBits     uint8 = 10
	sequenceBits     uint8 = 12
	maxWorkerID      int64 = -1 ^ (-1 << workerIDBits) // 1023
	maxSequence      int64 = -1 ^ (-1 << sequenceBits) // 4095
	workerIDShift    uint8 = sequenceBits
	timestampShift   uint8 = workerIDBits + sequenceBits
)

type Generator struct {
	mu           sync.Mutex
	lastTimestamp int64
	workerID     int64
	sequence     int64
}

func NewGenerator(workerID int64) (*Generator, error) {
	if workerID < 0 || workerID > maxWorkerID {
		return nil, errors.New("worker ID out of range")
	}
	return &Generator{
		workerID: workerID,
	}, nil
}

func (g *Generator) NextID() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now().UnixNano() / int64(time.Millisecond)

	if now < g.lastTimestamp {
		// Clock went backwards! Handle clock drift by waiting or returning error.
		// For simplicity, we spin-wait until the clock catches up.
		for now <= g.lastTimestamp {
			now = time.Now().UnixNano() / int64(time.Millisecond)
		}
	}

	if now == g.lastTimestamp {
		g.sequence = (g.sequence + 1) & maxSequence
		if g.sequence == 0 {
			// Sequence exhausted in this millisecond, wait for next millisecond
			for now <= g.lastTimestamp {
				now = time.Now().UnixNano() / int64(time.Millisecond)
			}
		}
	} else {
		g.sequence = 0
	}

	g.lastTimestamp = now

	id := ((now - epoch) << timestampShift) |
		(g.workerID << workerIDShift) |
		g.sequence

	return id
}

// Base62 Encoding
const base62Chars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

func Encode(num int64) string {
	if num == 0 {
		return string(base62Chars[0])
	}

	var bytes []byte
	base := int64(62)
	for num > 0 {
		rem := num % base
		bytes = append(bytes, base62Chars[rem])
		num = num / base
	}

	// Reverse the bytes
	for i, j := 0, len(bytes)-1; i < j; i, j = i+1, j-1 {
		bytes[i], bytes[j] = bytes[j], bytes[i]
	}

	return string(bytes)
}

func Decode(str string) (int64, error) {
	var num int64
	base := int64(62)

	for i := 0; i < len(str); i++ {
		char := str[i]
		var val int64
		if char >= '0' && char <= '9' {
			val = int64(char - '0')
		} else if char >= 'a' && char <= 'z' {
			val = int64(char - 'a' + 10)
		} else if char >= 'A' && char <= 'Z' {
			val = int64(char - 'A' + 36)
		} else {
			return 0, errors.New("invalid character in base62 string")
		}
		num = num*base + val
	}

	return num, nil
}
