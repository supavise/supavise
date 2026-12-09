package config

import (
	"errors"
	"fmt"
	"time"
)

// Logs is the [logs] section: what the dashboard's log pages and the MCP log tools read
// (internal/logs). It belongs to one server and is not synced across a cluster. Retention and size
// limits apply to what this server keeps. Supavise does not back the logs up, but a snapshot of the
// disk holds them, past the retention time and after a project is deleted.
type Logs struct {
	// Enabled collects logs. False collects nothing and the dashboard says where to read the
	// service logs instead; files already written still expire.
	Enabled bool `toml:"enabled"`
	// RetentionDays is how long a record is kept, 1 to 90.
	RetentionDays int `toml:"retention_days"`
	// MaxProjectMB is the size one project's logs may reach, a file counting as at least one 4 KiB
	// block, at least 64: half for the requests
	// the proxy served, half for what the services logged. MaxTotalMB is the same limit for the
	// whole server, split the same way.
	MaxProjectMB int `toml:"max_project_mb"`
	MaxTotalMB   int `toml:"max_total_mb"`
	// AuthLevel is the log level of the projects' Auth service: "warn" (failed requests, warnings
	// and errors) or "info", which also logs successful requests, with emails and client IPs, and
	// restarts a project's Auth service when it is next rendered.
	AuthLevel string `toml:"auth_level"`
}

const (
	LogsAuthWarn = "warn"
	LogsAuthInfo = "info"

	defaultLogsRetentionDays = 28
	maxLogsRetentionDays     = 90
	defaultLogsProjectMB     = 1024
	defaultLogsTotalMB       = 10240
	// minLogsMB leaves each half of a limit room for a few segments of 8 MiB.
	minLogsMB = 64
	// maxLogsMB keeps the byte counts well inside an int64 (it is 1 PiB).
	maxLogsMB = 1 << 30
)

// DefaultLogs returns the built-in [logs] defaults.
func DefaultLogs() Logs {
	return Logs{
		Enabled:       true,
		RetentionDays: defaultLogsRetentionDays,
		MaxProjectMB:  defaultLogsProjectMB,
		MaxTotalMB:    defaultLogsTotalMB,
		AuthLevel:     LogsAuthWarn,
	}
}

// Retention is how long a record is kept. A zero value, as in a Config built by hand, is the
// default; the same holds for the sizes below.
func (l Logs) Retention() time.Duration {
	d := l.RetentionDays
	if d <= 0 {
		d = defaultLogsRetentionDays
	}
	return time.Duration(d) * 24 * time.Hour
}

// ProjectClassBytes is the limit of one project in one class (gateway or journal): half of
// max_project_mb.
func (l Logs) ProjectClassBytes() int64 { return halfBytes(l.MaxProjectMB, defaultLogsProjectMB) }

// TotalClassBytes is the limit of one class on the whole server: half of max_total_mb.
func (l Logs) TotalClassBytes() int64 { return halfBytes(l.MaxTotalMB, defaultLogsTotalMB) }

func halfBytes(mb, def int) int64 {
	if mb <= 0 {
		mb = def
	}
	return int64(mb) << 20 / 2
}

// AuthLogLevel is the level the projects' Auth service logs at.
func (l Logs) AuthLogLevel() string {
	if l.AuthLevel == LogsAuthInfo {
		return LogsAuthInfo
	}
	return LogsAuthWarn
}

func (l Logs) validate() error {
	if l.RetentionDays < 1 || l.RetentionDays > maxLogsRetentionDays {
		return fmt.Errorf("config: logs.retention_days must be 1 to %d (logs.enabled = false turns logs off)", maxLogsRetentionDays)
	}
	if l.MaxProjectMB < minLogsMB || l.MaxProjectMB > maxLogsMB {
		return fmt.Errorf("config: logs.max_project_mb must be %d to %d", minLogsMB, maxLogsMB)
	}
	if l.MaxTotalMB < minLogsMB || l.MaxTotalMB > maxLogsMB {
		return fmt.Errorf("config: logs.max_total_mb must be %d to %d", minLogsMB, maxLogsMB)
	}
	switch l.AuthLevel {
	case "", LogsAuthWarn, LogsAuthInfo:
	default:
		return errors.New("config: logs.auth_level must be warn or info")
	}
	return nil
}
