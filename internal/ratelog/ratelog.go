// Package ratelog limits how often a repeated warning is logged, so that a
// flood (of refused connections, say) cannot flood the log too.
package ratelog

import (
	"sync"
	"time"
)

// Limiter allows one event per interval and counts those it holds back.
type Limiter struct {
	Interval time.Duration

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

// Allow reports whether to log now, and how many were held back since the
// last one logged.
func (l *Limiter) Allow() (ok bool, suppressed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.last.IsZero() && now.Sub(l.last) < l.Interval {
		l.suppressed++
		return false, 0
	}
	l.last, suppressed, l.suppressed = now, l.suppressed, 0
	return true, suppressed
}
