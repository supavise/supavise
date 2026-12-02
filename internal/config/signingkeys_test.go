package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSigningKeySettings(t *testing.T) {
	var a Auth
	if a.Cooldown() != 5*time.Minute || a.DeleteDelay() != 0 || !a.AutoMigrate() {
		t.Fatalf("defaults: %v %v %v", a.Cooldown(), a.DeleteDelay(), a.AutoMigrate())
	}
	if (Projects{}).SigningKeys() != SigningKeysRS256 {
		t.Fatal("a new project starts with RS256 unless the node says otherwise")
	}
	p := filepath.Join(t.TempDir(), "config.toml")
	write := func(body string) (*Config, error) {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	c, err := write("[auth]\nsigning_key_cooldown = \"0\"\nsigning_key_delete_delay = \"1h\"\nauto_migrate_signing_keys = \"off\"\n[projects]\ndefault_signing_keys = \"ES256\"\n")
	if err != nil || c.Auth.Cooldown() != 0 || c.Auth.DeleteDelay() != time.Hour || c.Auth.AutoMigrate() || c.Projects.SigningKeys() != SigningKeysES256 {
		t.Fatalf("explicit: %v %+v %+v", err, c.Auth, c.Projects)
	}
	for body, want := range map[string]string{
		"[auth]\nsigning_key_cooldown = \"soon\"\n":       "signing_key_cooldown",
		"[auth]\nsigning_key_delete_delay = \"-1h\"\n":    "signing_key_delete_delay",
		"[auth]\nauto_migrate_signing_keys = \"maybe\"\n": "auto_migrate_signing_keys",
		"[projects]\ndefault_signing_keys = \"eddsa\"\n":  "default_signing_keys",
	} {
		if _, err := write(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %s", body, err, want)
		}
	}
	t.Setenv("SUPAVISE_AUTH_SIGNING_KEY_COOLDOWN", "off")
	if c, err := write(""); err != nil || c.Auth.Cooldown() != 0 {
		t.Fatalf("env override: %v %+v", err, c.Auth)
	}
}
