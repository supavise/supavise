package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogsDefaults(t *testing.T) {
	c := Default()
	if c.Logs != DefaultLogs() || !c.Logs.Enabled || c.Logs.RetentionDays != 28 || c.Logs.MaxProjectMB != 1024 || c.Logs.MaxTotalMB != 10240 || c.Logs.AuthLevel != "warn" {
		t.Fatalf("defaults: %+v", c.Logs)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, l := range []Logs{DefaultLogs(), {}} { // a Config built by hand has the zero value
		if l.Retention() != 28*24*time.Hour || l.ProjectClassBytes() != 512<<20 || l.TotalClassBytes() != 5120<<20 || l.AuthLogLevel() != "warn" {
			t.Errorf("%+v: %v, %d, %d, %s", l, l.Retention(), l.ProjectClassBytes(), l.TotalClassBytes(), l.AuthLogLevel())
		}
	}
	if (Logs{AuthLevel: "info"}).AuthLogLevel() != "info" {
		t.Error("auth_level info")
	}
}

// A section that sets one key keeps the defaults of the others.
func TestLogsLoadAndEnv(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, p, "[logs]\nretention_days = 30\nmax_total_mb = 4096\n")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Logs{Enabled: true, RetentionDays: 30, MaxProjectMB: 1024, MaxTotalMB: 4096, AuthLevel: "warn"}); c.Logs != want {
		t.Fatalf("from the file: %+v", c.Logs)
	}
	t.Setenv("SUPAVISE_LOGS_ENABLED", "false")
	t.Setenv("SUPAVISE_LOGS_RETENTION_DAYS", "2")
	t.Setenv("SUPAVISE_LOGS_MAX_PROJECT_MB", "64")
	t.Setenv("SUPAVISE_LOGS_MAX_TOTAL_MB", "128")
	t.Setenv("SUPAVISE_LOGS_AUTH_LEVEL", "info")
	if c, err = Load(p); err != nil {
		t.Fatal(err)
	}
	if want := (Logs{RetentionDays: 2, MaxProjectMB: 64, MaxTotalMB: 128, AuthLevel: "info"}); c.Logs != want {
		t.Fatalf("from the environment: %+v", c.Logs)
	}
	t.Setenv("SUPAVISE_LOGS_RETENTION_DAYS", "91")
	if _, err = Load(p); err == nil || !strings.Contains(err.Error(), "logs.retention_days") {
		t.Fatalf("bad environment: %v", err)
	}
}

func TestLogsBounds(t *testing.T) {
	for _, ok := range []func(*Logs){
		func(l *Logs) { l.RetentionDays = 1 },
		func(l *Logs) { l.RetentionDays = 90 },
		func(l *Logs) { l.MaxProjectMB = 64 },
		func(l *Logs) { l.MaxTotalMB = 64 },
		func(l *Logs) { l.AuthLevel = "" },
		func(l *Logs) { l.Enabled = false },
	} {
		c := Default()
		ok(&c.Logs)
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c.Logs, err)
		}
	}
	for key, bad := range map[string][]func(*Logs){
		"retention_days": {func(l *Logs) { l.RetentionDays = 0 }, func(l *Logs) { l.RetentionDays = -1 }, func(l *Logs) { l.RetentionDays = 91 }},
		"max_project_mb": {func(l *Logs) { l.MaxProjectMB = 63 }, func(l *Logs) { l.MaxProjectMB = maxLogsMB + 1 }},
		"max_total_mb":   {func(l *Logs) { l.MaxTotalMB = 0 }, func(l *Logs) { l.MaxTotalMB = maxLogsMB + 1 }},
		"auth_level":     {func(l *Logs) { l.AuthLevel = "debug" }},
	} {
		for _, set := range bad {
			c := Default()
			set(&c.Logs)
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "logs."+key) {
				t.Errorf("%+v: %v", c.Logs, err)
			}
		}
	}
}
