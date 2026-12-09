package query

import (
	"errors"
	"io/fs"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// statusStale is how old the collector's status may be: it writes it every 5 seconds.
const statusStale = 30 * time.Second

// The reasons a node gives for a stream it does not collect.
const (
	whyNotInstalled = "the log collector is not installed on this server (run `sudo supavise system converge`)"
	whyNotRunning   = "the log collector on this server is not running"
	whyNoStatus     = "the status of the log collector on this server could not be read"
	whyNotFollowing = "the log collector on this server is not following the journal"
	whyPooler       = "the connection pooler on this server does not write structured logs"
)

// CollectorAvailability reads whether the collector follows the journal from its two files. The
// gateway streams are the daemon's own and are collected while it runs; the others need a recent
// status that says the collector follows, and the pooler's need it to write JSON.
func CollectorAvailability(statusPath, controlPath string, now func() time.Time) logs.Availability {
	if now == nil {
		now = time.Now
	}
	return collector{status: statusPath, control: controlPath, now: now}
}

type collector struct {
	status, control string
	now             func() time.Time
}

// Unavailable implements logs.Availability.
func (c collector) Unavailable(s logs.Stream) string {
	control, controlErr := logs.ReadControl(c.control)
	if controlErr == nil && !control.Enabled {
		return PeerDisabled
	}
	if !logs.FromJournal(s) {
		return ""
	}
	status, err := logs.ReadStatus(c.status)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return whyNotInstalled
	case err != nil:
		return whyNoStatus
	case c.now().Sub(status.Updated) > statusStale:
		return whyNotRunning
	case !status.Following:
		if status.Reason != "" {
			return whyNotFollowing + ": " + logs.Cut(status.Reason, 200)
		}
		return whyNotFollowing
	case s == logs.Supavisor && controlErr == nil && !control.PoolerStructured():
		return whyPooler
	}
	return ""
}
