package auth

import (
	"sync"
	"time"
)

// FailLimiter: > max falhas em 10 min por IP → bloqueio 15 min (§4.2).
type FailLimiter struct {
	mu      sync.Mutex
	Max     int
	Window  time.Duration
	Block   time.Duration
	fails   map[string][]time.Time
	blocked map[string]time.Time
	Now     func() time.Time
}

func NewFailLimiter(max int) *FailLimiter {
	return &FailLimiter{Max: max, Window: 10 * time.Minute, Block: 15 * time.Minute, fails: map[string][]time.Time{}, blocked: map[string]time.Time{}, Now: time.Now}
}

func (l *FailLimiter) Blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	until, ok := l.blocked[ip]
	if ok && l.Now().Before(until) {
		return true
	}
	delete(l.blocked, ip)
	return false
}

// Fail regista uma falha; devolve true se o IP passou a estar bloqueado.
func (l *FailLimiter) Fail(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	var keep []time.Time
	for _, t := range l.fails[ip] {
		if now.Sub(t) < l.Window {
			keep = append(keep, t)
		}
	}
	keep = append(keep, now)
	l.fails[ip] = keep
	if len(keep) > l.Max {
		l.blocked[ip] = now.Add(l.Block)
		delete(l.fails, ip)
		return true
	}
	return false
}
