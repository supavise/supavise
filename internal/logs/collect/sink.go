package collect

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/store"
)

// A control file older than this says nothing about which projects are gone.
const keepFresh = 60 * time.Second

// JournalStore is the writer of the journal class: the store under Root, opened with the first
// control file and given the limits of each later one. Its Sink method is Options.Sink.
type JournalStore struct {
	Root string
	Now  func() time.Time
	Log  *slog.Logger
	// Free replaces the look at the disk's free space in tests.
	Free func(path string) (free, total uint64, err error)

	mu     sync.Mutex
	ctl    logs.Control
	refs   map[string]bool
	st     *store.Store
	cancel context.CancelFunc
	done   chan struct{}
	warned time.Time
}

func (j *JournalStore) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// limits are those of the control file; a missing one is the default, never "no limit".
func limits(c logs.Control) (retention time.Duration, maxProject, maxTotal int64) {
	def := config.DefaultLogs()
	retention, maxProject, maxTotal = time.Duration(c.RetentionSeconds)*time.Second, c.MaxProjectBytes, c.MaxTotalBytes
	if retention <= 0 {
		retention = def.Retention()
	}
	if maxProject <= 0 {
		maxProject = def.ProjectClassBytes()
	}
	if maxTotal <= 0 {
		maxTotal = def.TotalClassBytes()
	}
	return retention, maxProject, maxTotal
}

// Sink implements Options.Sink. The store it returns also prunes and sweeps on its own, whether or
// not anything is appended. It returns nil while the store cannot be opened.
func (j *JournalStore) Sink(c logs.Control) logs.Sink {
	j.mu.Lock()
	j.ctl = c
	j.refs = make(map[string]bool, len(c.Refs))
	for _, r := range c.Refs {
		j.refs[r] = true
	}
	st := j.st
	j.mu.Unlock()

	retention, maxProject, maxTotal := limits(c)
	if st != nil {
		st.SetLimits(retention, maxProject, maxTotal)
		return st
	}
	var streams []logs.Stream
	for _, s := range logs.Streams() {
		if logs.FromJournal(s) {
			streams = append(streams, s)
		}
	}
	log := j.Log
	if log == nil {
		log = slog.Default()
	}
	st, err := store.Open(store.Options{
		Root: j.Root, Streams: streams,
		Retention: retention, MaxProjectBytes: maxProject, MaxTotalBytes: maxTotal,
		Keep: j.keep, Free: j.Free, Now: j.Now, Log: log,
	})
	if err != nil {
		if now := j.now(); now.Sub(j.warned) >= time.Minute {
			j.warned = now
			log.Warn("logs collector: cannot open the log store", "err", err)
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	j.mu.Lock()
	j.st, j.cancel, j.done = st, cancel, done
	j.mu.Unlock()
	go func() {
		defer close(done)
		_ = st.Run(ctx)
	}()
	return st
}

// keep says whether ref is registered, as far as a control file can: one that is old (the daemon
// is down, or its registry reads fail) deletes nothing.
func (j *JournalStore) keep(ref string) (keep, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	age := j.now().Sub(j.ctl.Generated)
	if j.ctl.Generated.IsZero() || age >= keepFresh {
		return false, false
	}
	return j.refs[ref], true
}

// Close ends the pruning and closes the store.
func (j *JournalStore) Close() error {
	j.mu.Lock()
	st, cancel, done := j.st, j.cancel, j.done
	j.st, j.cancel, j.done = nil, nil, nil
	j.mu.Unlock()
	if st == nil {
		return nil
	}
	cancel()
	<-done
	return st.Close()
}
