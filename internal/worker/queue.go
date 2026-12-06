package worker

import "sync"

// queue holds the events a session has for its caller until the channel
// takes them. A session never waits for a slow client: past limit bytes the
// queue reports that it overflowed and takes no more.
type queue struct {
	mu     sync.Mutex
	events [][]byte
	bytes  int
	limit  int
	full   bool
	// ready is signalled when the queue has events.
	ready chan struct{}
}

func newQueue(limit int) *queue {
	return &queue{limit: limit, ready: make(chan struct{}, 1)}
}

// put adds an event and reports whether the queue still had room for it.
func (q *queue) put(event []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.full || q.bytes+len(event) > q.limit {
		q.full = true
		return false
	}
	q.events = append(q.events, event)
	q.bytes += len(event)
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return true
}

// take returns the queued events, oldest first.
func (q *queue) take() [][]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	events := q.events
	q.events, q.bytes = nil, 0
	return events
}
