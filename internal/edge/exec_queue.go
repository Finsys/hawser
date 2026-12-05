package edge

import (
	"sync"
	"time"

	"github.com/Finsys/hawser/internal/log"
)

// execQueueSize bounds the input waiting for one exec session. A session that falls this far
// behind belongs to a process that is not reading stdin, so further input is dropped rather
// than stalling the WebSocket read loop for every other request.
const execQueueSize = 1024

// execInputQueue delivers the input and resize messages of each exec session one at a time,
// in the order the read loop received them. Every other message type is still handled
// concurrently; only keystrokes need ordering.
type execInputQueue struct {
	mu     sync.Mutex
	queues map[string]chan []byte
	handle func([]byte)
	// A worker with nothing to do for this long exits, so input that arrives for a session
	// that has already ended does not leave a goroutine behind until the next reconnect.
	idle time.Duration
}

func newExecInputQueue(handle func([]byte)) *execInputQueue {
	return &execInputQueue{queues: make(map[string]chan []byte), handle: handle, idle: 2 * time.Minute}
}

// enqueue never blocks: the read loop calls it and must keep reading.
func (q *execInputQueue) enqueue(execID string, data []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ch, ok := q.queues[execID]
	if !ok {
		ch = make(chan []byte, execQueueSize)
		q.queues[execID] = ch
		go q.work(execID, ch)
	}
	select {
	case ch <- data:
	default:
		log.Warnf("Exec input queue full, dropping input for %s", execID)
	}
}

func (q *execInputQueue) work(execID string, ch chan []byte) {
	timer := time.NewTimer(q.idle)
	defer timer.Stop()
	for {
		select {
		case msg, ok := <-ch:
			if !ok || !q.live(execID, ch) {
				return
			}
			q.handle(msg)
			// Go 1.23+ timer semantics: Reset discards a pending fire, no drain needed.
			timer.Reset(q.idle)
		case <-timer.C:
			// Exit only while nothing is queued, so a later message starts a fresh worker and
			// never runs alongside this one.
			q.mu.Lock()
			if q.queues[execID] == ch && len(ch) == 0 {
				delete(q.queues, execID)
				q.mu.Unlock()
				return
			}
			q.mu.Unlock()
			timer.Reset(q.idle)
		}
	}
}

// live reports whether ch is still the session's queue; input left behind by remove is dropped.
func (q *execInputQueue) live(execID string, ch chan []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queues[execID] == ch
}

// remove stops the session's worker and drops input it has not handled yet: the session is
// gone, so delivering it would only retry against a missing session.
func (q *execInputQueue) remove(execID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ch, ok := q.queues[execID]; ok {
		close(ch)
		delete(q.queues, execID)
	}
}

func (q *execInputQueue) removeAll() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, ch := range q.queues {
		close(ch)
		delete(q.queues, id)
	}
}
