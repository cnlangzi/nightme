package review

// The log capture the tests read.
//
// A review runs on its own goroutine, and it keeps running after the
// test that started it is done: the delivery queues the findings and
// the chat logs it. A test that installs a global logger therefore
// shares its buffer with goroutines it does not own — the buffer has
// to be safe against concurrent writers, or the race detector finds
// it.

import (
	"bytes"
	"sync"
)

// syncBuffer is a bytes.Buffer a goroutine can write into while the
// test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns what the buffer holds.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
