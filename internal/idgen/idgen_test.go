package idgen

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBase62RoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		value int64
	}{
		{"zero", 0},
		{"one", 1},
		{"small_prime", 61},
		{"base", 62},
		{"base_plus_one", 63},
		{"large", 982347891234},
		{"max_int64", 9223372036854775807},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encoded := Encode(tc.value)
			decoded, err := Decode(encoded)
			require.NoError(t, err)
			assert.Equal(t, tc.value, decoded)
		})
	}
}

func TestBase62DecodeErrors(t *testing.T) {
	_, err := Decode("abc#123")
	assert.Error(t, err)
}

func TestSnowflakeGeneratorUniqueness(t *testing.T) {
	gen, err := NewGenerator(1)
	require.NoError(t, err)

	const numGoroutines = 10
	const numIDsPerGoroutine = 1000

	var wg sync.WaitGroup
	idsChan := make(chan int64, numGoroutines*numIDsPerGoroutine)

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < numIDsPerGoroutine; j++ {
				idsChan <- gen.NextID()
			}
		}()
	}

	wg.Wait()
	close(idsChan)

	// Collect and check for uniqueness
	seen := make(map[int64]bool)
	for id := range idsChan {
		if seen[id] {
			t.Errorf("Duplicate ID detected: %d", id)
		}
		seen[id] = true
	}

	assert.Equal(t, numGoroutines*numIDsPerGoroutine, len(seen))
}

func TestNewGeneratorBoundaries(t *testing.T) {
	_, err := NewGenerator(-1)
	assert.Error(t, err)

	_, err = NewGenerator(1024)
	assert.Error(t, err)

	_, err = NewGenerator(0)
	assert.NoError(t, err)

	_, err = NewGenerator(1023)
	assert.NoError(t, err)
}
