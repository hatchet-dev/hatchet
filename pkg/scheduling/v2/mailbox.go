package v2

import "sync"

// mailbox is what a producer has handed one consumer and the consumer has not taken yet. A put
// merges into whatever is waiting, so the producer neither blocks nor drops, and the consumer takes
// everything that arrived since its last take in one go.
type mailbox[T any] struct {
	mu      sync.Mutex
	waiting T
	// ready holds a signal while something may be waiting; a take that finds nothing is harmless
	ready chan struct{}
}

func newMailbox[T any]() *mailbox[T] {
	return &mailbox[T]{ready: make(chan struct{}, 1)}
}

func (b *mailbox[T]) put(merge func(waiting *T)) {
	b.mu.Lock()
	merge(&b.waiting)
	b.mu.Unlock()

	select {
	case b.ready <- struct{}{}:
	default:
	}
}

func (b *mailbox[T]) take() T {
	b.mu.Lock()
	defer b.mu.Unlock()

	t := b.waiting
	var zero T
	b.waiting = zero

	return t
}
