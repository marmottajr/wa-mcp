package feed

import (
	"sync"
	"testing"
	"time"
)

func TestNotifierWakesAllWaiters(t *testing.T) {
	var n Notifier
	n.Notify() // without waiters: no effect, no panic
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		ch := n.Changed()
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Error("not woken")
			}
		}()
	}
	n.Notify()
	wg.Wait()
	select {
	case <-n.Changed():
		t.Fatal("a new channel must not be signalled by an old Notify")
	default:
	}
}

func TestNilNotifier(t *testing.T) {
	var n *Notifier
	n.Notify()
	if n.Changed() != nil {
		t.Fatal("nil notifier must return a nil channel")
	}
}

func TestSlotsCaps(t *testing.T) {
	s := &Slots{Total: 3, PerKey: 2}
	r1, ok1 := s.Acquire("a")
	_, ok2 := s.Acquire("a")
	if _, ok := s.Acquire("a"); !ok1 || !ok2 || ok {
		t.Fatal("per-key cap")
	}
	if _, ok := s.Acquire("b"); !ok {
		t.Fatal("another key must still get a slot")
	}
	if _, ok := s.Acquire("c"); ok {
		t.Fatal("total cap")
	}
	r1()
	if _, ok := s.Acquire("c"); !ok || s.InUse() != 3 {
		t.Fatal("released slot not reusable")
	}
}
