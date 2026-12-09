package lifecycle

import (
	"context"
	"maps"
	"testing"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/units"
)

// [logs] auth_level changes one line of a user project's Auth environment and nothing else. At the
// default the environment is byte for byte what it is without a [logs] section, so an upgrade to a
// release that collects logs restarts no project (TestPrimaryUnitsMatchV011 holds that against the
// older release).
func TestAuthLogLevel(t *testing.T) {
	pl, cfg := testPlane(t)
	user := testProject(cfg, "abcdefghijklmnopqrst", 2)
	system := &registry.Project{Ref: config.SystemRef, Class: ClassSystem, Engine: registry.EnginePostgres, Limits: cfg.Defaults}
	keys := goldenKeys()
	render := func(p *registry.Project, l config.Logs) (map[string]string, string) {
		t.Helper()
		cfg.Logs = l
		spec, err := pl.authSpec(context.Background(), p, keys)
		if err != nil {
			t.Fatal(err)
		}
		text, err := units.FormatEnv(spec.Env)
		if err != nil {
			t.Fatal(err)
		}
		return spec.Env, string(text)
	}
	info := config.DefaultLogs()
	info.AuthLevel = config.LogsAuthInfo
	// The level is about the journal as much as the store, so it holds with collection off too.
	infoOff := info
	infoOff.Enabled = false

	for _, p := range []*registry.Project{user, system} {
		base, baseText := render(p, config.Logs{}) // no [logs] section at all
		if got := base["GOTRUE_LOG_LEVEL"]; got != "warn" {
			t.Fatalf("%s without [logs]: GOTRUE_LOG_LEVEL = %q", p.Ref, got)
		}
		if _, text := render(p, config.DefaultLogs()); text != baseText {
			t.Errorf("%s: the default [logs] changes the Auth environment", p.Ref)
		}
		want := "info"
		if p == system {
			want = "warn"
		}
		for _, l := range []config.Logs{info, infoOff} {
			env, _ := render(p, l)
			if got := env["GOTRUE_LOG_LEVEL"]; got != want {
				t.Errorf("%s with %+v: GOTRUE_LOG_LEVEL = %q, want %q", p.Ref, l, got, want)
			}
			env = maps.Clone(env)
			env["GOTRUE_LOG_LEVEL"] = base["GOTRUE_LOG_LEVEL"]
			if !maps.Equal(env, base) {
				t.Errorf("%s: auth_level changes more than the log level", p.Ref)
			}
		}
	}

	// A project's saved auth settings are merged after the level and win over it.
	pl.opts.Settings = &fakeSettings{auth: map[string]string{"GOTRUE_LOG_LEVEL": "error"}}
	if env, _ := render(user, info); env["GOTRUE_LOG_LEVEL"] != "error" {
		t.Errorf("saved settings: GOTRUE_LOG_LEVEL = %q, want error", env["GOTRUE_LOG_LEVEL"])
	}
}
