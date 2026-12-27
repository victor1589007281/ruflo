package ptc

import (
	"context"
	"errors"
	"sync"
)

var errSchedulerClosed = errors.New("ptc scheduler closed")

// Scheduler enforces MiniMax PTC subcall concurrency semantics:
//   - concurrency-safe read-only tools run in parallel up to maxParallel;
//   - serial tools (Bash, writes/edits, MCP, non-concurrency-safe) run alone;
//   - a waiting serial call at the queue head blocks later parallel calls so a
//     stream of reads cannot starve an edit/shell call.
//
// Tickets are enqueued synchronously in guest call order (Enqueue happens on the
// JS loop goroutine); the subcall goroutine then waits on Ticket.Wait.
type Scheduler struct {
	mu           sync.Mutex
	maxParallel  int
	queue        []*Ticket
	active       int
	activeSerial bool
	closed       bool
}

// Ticket is one queued subcall slot request.
type Ticket struct {
	sched    *Scheduler
	serial   bool
	ready    chan struct{}
	granted  bool
	released bool
	canceled bool
	err      error
}

// NewScheduler creates a scheduler with the given parallel cap (<=0 -> 16).
func NewScheduler(maxParallel int) *Scheduler {
	if maxParallel <= 0 {
		maxParallel = 16
	}
	return &Scheduler{maxParallel: maxParallel}
}

// Enqueue appends a ticket in call order and pumps the queue.
func (s *Scheduler) Enqueue(serial bool) *Ticket {
	t := &Ticket{sched: s, serial: serial, ready: make(chan struct{})}
	s.mu.Lock()
	if s.closed {
		t.err = errSchedulerClosed
		close(t.ready)
		s.mu.Unlock()
		return t
	}
	s.queue = append(s.queue, t)
	s.pumpLocked()
	s.mu.Unlock()
	return t
}

// Wait blocks until the ticket is granted or ctx is canceled. On success the
// caller owns a slot and must call s.Release(t) exactly once.
func (t *Ticket) Wait(ctx context.Context) error {
	if t == nil {
		return errSchedulerClosed
	}
	select {
	case <-t.ready:
		return t.err
	case <-ctx.Done():
		s := t.sched
		s.mu.Lock()
		if t.granted {
			// Granted concurrently with cancellation: wait took ownership and
			// must return the slot itself.
			if !t.released {
				t.released = true
				if s.active > 0 {
					s.active--
				}
				if t.serial {
					s.activeSerial = false
				}
				s.pumpLocked()
			}
			s.mu.Unlock()
			return ctx.Err()
		}
		if !t.canceled {
			t.canceled = true
			t.err = ctx.Err()
			for i, q := range s.queue {
				if q == t {
					s.queue = append(s.queue[:i], s.queue[i+1:]...)
					break
				}
			}
			close(t.ready)
			s.pumpLocked()
		}
		s.mu.Unlock()
		return ctx.Err()
	}
}

// Release frees a previously granted slot and pumps the queue.
func (s *Scheduler) Release(t *Ticket) {
	if s == nil || t == nil {
		return
	}
	s.mu.Lock()
	if t.granted && !t.released {
		t.released = true
		if s.active > 0 {
			s.active--
		}
		if t.serial {
			s.activeSerial = false
		}
		s.pumpLocked()
	}
	s.mu.Unlock()
}

// Close stops accepting new tickets and fails queued waiters. In-flight calls
// are not canceled here (the caller cancels their context).
func (s *Scheduler) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for _, t := range s.queue {
		if !t.canceled {
			t.canceled = true
			t.err = errSchedulerClosed
			close(t.ready)
		}
	}
	s.queue = nil
	s.mu.Unlock()
}

func (s *Scheduler) pumpLocked() {
	for len(s.queue) > 0 {
		head := s.queue[0]
		if head.serial {
			// Serial calls require exclusive access. If anything is active,
			// keep the serial ticket at the head so later parallel tickets
			// cannot leapfrog it (anti-starvation).
			if s.active > 0 {
				return
			}
			s.queue = s.queue[1:]
			head.granted = true
			s.active = 1
			s.activeSerial = true
			close(head.ready)
			continue
		}
		if s.activeSerial || s.active >= s.maxParallel {
			return
		}
		s.queue = s.queue[1:]
		head.granted = true
		s.active++
		close(head.ready)
	}
}

// Active returns the number of active slots (tests/observability).
func (s *Scheduler) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// State returns (active, activeSerial, queued) for tests.
func (s *Scheduler) State() (int, bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, s.activeSerial, len(s.queue)
}
