package edge

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder collects the messages a queue hands over, per session.
type recorder struct {
	mu   sync.Mutex
	seen map[string][]int
}

func (r *recorder) handle(data []byte) {
	id, n, _ := strings.Cut(string(data), ":")
	v, _ := strconv.Atoi(n)
	// Uneven handling time, so any concurrency between messages of one session would show.
	time.Sleep(time.Duration(rand.Intn(200)) * time.Microsecond)
	r.mu.Lock()
	r.seen[id] = append(r.seen[id], v)
	r.mu.Unlock()
}

func (r *recorder) count(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen[id])
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestExecInputKeepsTypingOrderPerSession(t *testing.T) {
	r := &recorder{seen: map[string][]int{}}
	q := newExecInputQueue(r.handle)
	sessions := []string{"a", "b", "c"}
	const n = 500
	for i := 0; i < n; i++ {
		for _, id := range sessions {
			q.enqueue(id, []byte(fmt.Sprintf("%s:%d", id, i)))
		}
	}
	for _, id := range sessions {
		waitFor(t, "session "+id, func() bool { return r.count(id) == n })
		r.mu.Lock()
		for i, v := range r.seen[id] {
			if v != i {
				r.mu.Unlock()
				t.Fatalf("session %s: position %d got message %d", id, i, v)
			}
		}
		r.mu.Unlock()
	}
}

func TestStuckSessionDoesNotHoldUpOthers(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	handled := map[string]int{}
	q := newExecInputQueue(func(data []byte) {
		id, _, _ := strings.Cut(string(data), ":")
		if id == "stuck" {
			<-release
		}
		mu.Lock()
		handled[id]++
		mu.Unlock()
	})
	defer close(release)

	q.enqueue("stuck", []byte("stuck:0"))
	q.enqueue("live", []byte("live:0"))
	waitFor(t, "the live session", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return handled["live"] == 1
	})
}

func TestEnqueueNeverBlocksTheReadLoop(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	handled := 0
	q := newExecInputQueue(func([]byte) {
		<-release
		mu.Lock()
		handled++
		mu.Unlock()
	})

	done := make(chan struct{})
	go func() {
		for i := 0; i < execQueueSize+50; i++ {
			q.enqueue("s", []byte("s:"+strconv.Itoa(i)))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue blocked on a session that is not reading")
	}
	close(release)
	// One message is held by the worker, the buffer holds the rest up to its size.
	waitFor(t, "queued input", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return handled >= execQueueSize
	})
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if handled > execQueueSize+1 {
		t.Fatalf("handled %d messages, the queue holds at most %d", handled, execQueueSize+1)
	}
}

func TestIdleWorkerExitsAndLaterInputStillArrivesInOrder(t *testing.T) {
	r := &recorder{seen: map[string][]int{}}
	q := newExecInputQueue(r.handle)
	q.idle = 10 * time.Millisecond

	q.enqueue("s", []byte("s:0"))
	waitFor(t, "first message", func() bool { return r.count("s") == 1 })
	waitFor(t, "the idle worker to exit", func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.queues) == 0
	})

	for i := 1; i <= 100; i++ {
		q.enqueue("s", []byte("s:"+strconv.Itoa(i)))
	}
	waitFor(t, "later messages", func() bool { return r.count("s") == 101 })
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, v := range r.seen["s"] {
		if v != i {
			t.Fatalf("position %d got message %d", i, v)
		}
	}
}

func TestRemoveDropsInputForTheEndedSession(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	handled := 0
	q := newExecInputQueue(func([]byte) {
		<-release
		mu.Lock()
		handled++
		mu.Unlock()
	})
	for i := 0; i < 50; i++ {
		q.enqueue("s", []byte("s:"+strconv.Itoa(i)))
	}
	q.remove("s")
	close(release)
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	// Only the message the worker already held may finish.
	if handled > 1 {
		t.Fatalf("handled %d messages after remove, want at most 1", handled)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.queues) != 0 {
		t.Fatalf("queues left after remove: %d", len(q.queues))
	}
}

func TestExecInputID(t *testing.T) {
	cases := []struct {
		msg  string
		id   string
		want bool
	}{
		{`{"type":"exec_input","execId":"e1","data":"YQ=="}`, "e1", true},
		{`{"type":"exec_resize","execId":"e2","cols":80,"rows":24}`, "e2", true},
		{`{"type":"exec_start","execId":"e3"}`, "", false},
		{`{"type":"exec_end","execId":"e4"}`, "", false},
		{`{"type":"request","requestId":"r1"}`, "", false},
		{`{"type":"exec_input"}`, "", false},
		{`not json`, "", false},
	}
	for _, c := range cases {
		id, ok := execInputID([]byte(c.msg))
		if ok != c.want || id != c.id {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.msg, id, ok, c.id, c.want)
		}
	}
}

func TestInputArrivingAsTheIdleWorkerExitsIsNotLost(t *testing.T) {
	r := &recorder{seen: map[string][]int{}}
	q := newExecInputQueue(r.handle)
	q.idle = 5 * time.Millisecond

	q.enqueue("s", []byte("s:0"))
	waitFor(t, "first message", func() bool { return r.count("s") == 1 })

	// Hold the lock past the idle timeout: the worker is now waiting for it inside its exit
	// branch. Queue a message the way enqueue does, under the lock, then let the worker decide.
	q.mu.Lock()
	time.Sleep(30 * time.Millisecond)
	q.queues["s"] <- []byte("s:1")
	q.mu.Unlock()

	waitFor(t, "the message queued during the idle exit", func() bool { return r.count("s") == 2 })
}
