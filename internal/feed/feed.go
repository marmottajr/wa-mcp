// Package feed: in-process wake-up signal for the events_feed table. Writers call Notify AFTER their
// commit; readers (get_updates with wait_seconds) wait on a channel instead of polling the database.
// It carries no data: whoever wakes up queries the table again, so a spurious signal is harmless.
package feed

import "sync"

// Notifier is a broadcast signal. The zero value is ready to use; a nil Notifier never signals.
type Notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

// Changed returns a channel closed by the next Notify. Take it BEFORE querying the table: a commit
// between the query and the wait is then never missed.
func (n *Notifier) Changed() <-chan struct{} {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

// Notify wakes every current waiter. Never blocks.
func (n *Notifier) Notify() {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}

// Slots caps concurrent waiters, in total and per key.
type Slots struct {
	Total, PerKey int

	mu   sync.Mutex
	used int
	keys map[string]int
}

// Acquire reserves a slot; ok=false when a cap is reached. release must be called exactly once.
func (s *Slots) Acquire(key string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used >= s.Total || s.keys[key] >= s.PerKey {
		return nil, false
	}
	if s.keys == nil {
		s.keys = map[string]int{}
	}
	s.used++
	s.keys[key]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used--
		if s.keys[key]--; s.keys[key] <= 0 {
			delete(s.keys, key)
		}
	}, true
}

// InUse returns the number of reserved slots.
func (s *Slots) InUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}
