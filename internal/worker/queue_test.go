package worker

import "testing"

func TestQueueStopsAtItsLimit(t *testing.T) {
	q := newQueue(10)
	if !q.put(make([]byte, 6)) || q.put(make([]byte, 6)) {
		t.Fatal("the queue did not stop at its limit")
	}
	if q.put(make([]byte, 1)) {
		t.Fatal("a full queue took another event")
	}
	if events := q.take(); len(events) != 1 || len(events[0]) != 6 {
		t.Fatalf("the queue held %d events", len(events))
	}
}
