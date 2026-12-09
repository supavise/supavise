package query

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// Beside the number of queries a node runs at once: how many of them one project and one caller
// may hold, how many may wait, and for how long. A Studio page sends rows, chart and count
// together, so a project gets two. A project or a caller may hold half of the waiting places, so
// that it cannot leave the others without one.
const (
	maxPerProject   = 2
	maxPerUser      = 2
	maxWaiting      = 16
	maxWaitingShare = maxWaiting / 2
	maxWait         = 10 * time.Second
)

var errBusy = errors.New("logs: busy")

// limiter admits queries: at most max at once, with shares by project and caller. Those that
// wait are admitted in the order they came, skipping the ones whose own share is full.
type limiter struct {
	max  int
	wait time.Duration

	mu      sync.Mutex
	running int
	byRef   map[string]int
	byUser  map[string]int
	queue   []*waiter
}

type waiter struct {
	ref, user string
	admitted  chan struct{}
}

func newLimiter(max int) *limiter {
	return &limiter{max: max, wait: maxWait, byRef: map[string]int{}, byUser: map[string]int{}}
}

func (l *limiter) fits(ref, user string) bool {
	return l.running < l.max && l.byRef[ref] < maxPerProject && (user == "" || l.byUser[user] < maxPerUser)
}

func (l *limiter) take(ref, user string) {
	l.running++
	l.byRef[ref]++
	if user != "" {
		l.byUser[user]++
	}
}

// shareWaits reports whether ref or user already holds its share of the waiting places.
func (l *limiter) shareWaits(ref, user string) bool {
	byRef, byUser := 0, 0
	for _, w := range l.queue {
		if w.ref == ref {
			byRef++
		}
		if user != "" && w.user == user {
			byUser++
		}
	}
	return byRef >= maxWaitingShare || byUser >= maxWaitingShare
}

// acquire waits for a place for a query of ref by user ("" is not limited as a caller). The
// returned function gives the place back.
func (l *limiter) acquire(ctx context.Context, ref, user string) (func(), error) {
	release := sync.OnceFunc(func() { l.release(ref, user) })
	l.mu.Lock()
	// Whoever waits does not fit, so a newcomer that does goes ahead of nobody it could block.
	if l.fits(ref, user) {
		l.take(ref, user)
		l.mu.Unlock()
		return release, nil
	}
	if len(l.queue) >= maxWaiting || l.shareWaits(ref, user) {
		l.mu.Unlock()
		return nil, errBusy
	}
	w := &waiter{ref: ref, user: user, admitted: make(chan struct{})}
	l.queue = append(l.queue, w)
	l.mu.Unlock()

	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case <-w.admitted:
		return release, nil
	case <-ctx.Done():
	case <-timer.C:
	}
	l.mu.Lock()
	i := slices.Index(l.queue, w)
	if i >= 0 {
		l.queue = slices.Delete(l.queue, i, i+1)
	}
	l.mu.Unlock()
	if i < 0 { // admitted while giving up
		release()
	}
	return nil, errBusy
}

func (l *limiter) release(ref, user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	if l.byRef[ref]--; l.byRef[ref] <= 0 {
		delete(l.byRef, ref)
	}
	if user != "" {
		if l.byUser[user]--; l.byUser[user] <= 0 {
			delete(l.byUser, user)
		}
	}
	l.queue = slices.DeleteFunc(l.queue, func(w *waiter) bool {
		if !l.fits(w.ref, w.user) {
			return false
		}
		l.take(w.ref, w.user)
		close(w.admitted)
		return true
	})
}
