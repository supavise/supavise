package query

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/mesh/peerapi"
)

func (l *limiter) waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queue)
}

func until(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestLimiterShares(t *testing.T) {
	l := newLimiter(4)
	l.wait = time.Millisecond
	ctx := context.Background()
	must := func(ref, user string) func() {
		t.Helper()
		r, err := l.acquire(ctx, ref, user)
		if err != nil {
			t.Fatal(ref, user, err)
		}
		return r
	}
	not := func(ref, user string) {
		t.Helper()
		if _, err := l.acquire(ctx, ref, user); !errors.Is(err, errBusy) {
			t.Fatal(ref, user, err)
		}
	}
	a, b := must("p1", "u1"), must("p1", "u2")
	not("p1", "u3") // the project's two
	c := must("p2", "u1")
	not("p3", "u1") // the caller's two
	d := must("p3", "")
	not("p4", "u4") // all four
	a()
	a() // giving back twice gives back once
	e := must("p4", "u4")
	not("p5", "u5")
	for _, r := range []func(){b, c, d, e} {
		r()
	}
	if l.running != 0 || len(l.byRef) != 0 || len(l.byUser) != 0 || len(l.queue) != 0 {
		t.Fatalf("%+v", l)
	}
}

func TestLimiterQueue(t *testing.T) {
	l := newLimiter(1)
	first, err := l.acquire(context.Background(), "p0", "u0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, maxWaiting)
	for i := range maxWaiting {
		go func() {
			release, err := l.acquire(context.Background(), fmt.Sprint("p", i), fmt.Sprint("u", i))
			if err == nil {
				release()
			}
			done <- err
		}()
	}
	until(t, func() bool { return l.waiting() == maxWaiting })
	if _, err := l.acquire(context.Background(), "late", ""); !errors.Is(err, errBusy) {
		t.Fatal("a seventeenth waited", err)
	}
	first()
	for range maxWaiting {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// A canceled waiter leaves the queue.
	first, _ = l.acquire(context.Background(), "p0", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.acquire(ctx, "p1", ""); !errors.Is(err, errBusy) || l.waiting() != 0 {
		t.Fatal(err, l.waiting())
	}
	first()
}

// gate holds scans until it is opened.
type gate struct {
	*logtest.Store
	in, open chan struct{}
}

func (g gate) Scan(ctx context.Context, q logs.Scan, v logs.Visitor) (logs.ScanStats, error) {
	g.in <- struct{}{}
	<-g.open
	return g.Store.Scan(ctx, q, v)
}

func TestBusy(t *testing.T) {
	g := gate{Store: logtest.New(), in: make(chan struct{}, 16), open: make(chan struct{})}
	e := newEngine(g, func(o *Options) { o.Running = 1 })
	e.own.wait, e.remote.wait = time.Millisecond, time.Millisecond
	done := make(chan logs.QueryResult, 2)
	go func() { done <- ask(e, edgeList) }()
	<-g.in
	refused(t, ask(e, edgeList), "busy on this server; try again")
	// The leader's requests have a pool of their own.
	in := peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: edgeList, Now: now}
	go func() {
		_, err := e.ServePeer(context.Background(), ref, in)
		done <- logs.QueryResult{Error: fmt.Sprint(err)}
	}()
	<-g.in
	res, err := e.ServePeer(context.Background(), ref, in)
	if err != nil || !refusedAs(&res, peerBusy) {
		t.Fatal(res, err)
	}
	close(g.open)
	<-done
	<-done
	rows(t, ask(e, edgeList), 0)
}

func TestRunningDefault(t *testing.T) {
	e := New(Options{})
	if e.own.max < 1 || e.own.max > 4 || e.remote.max != e.own.max {
		t.Fatal(e.own.max, e.remote.max)
	}
}
