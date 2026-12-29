package input

import (
	"sync"
	"time"
)

// Sliding one-second window. Session and process budgets survive transport
// replacement. Failed preparations also consume budget.
type TextLimit struct {
	mu     sync.Mutex
	recent []time.Time
}

func (l *TextLimit) Allow(now time.Time, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.recent) > 0 && now.Sub(l.recent[0]) >= time.Second {
		l.recent = l.recent[1:]
	}
	if len(l.recent) >= limit {
		return false
	}
	l.recent = append(l.recent, now)
	return true
}

var processTextLimit TextLimit
