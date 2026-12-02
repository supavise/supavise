package lifecycle

import (
	"testing"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/secrets"
)

func TestSigningChoiceFollowsTheKeyInUse(t *testing.T) {
	now := time.Now()
	const ref = "abcdefghijklmnopqrst"
	k, err := secrets.NewProjectKeys(ref, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := SigningChoice(nil); got != config.SigningKeysLegacy {
		t.Errorf("nil keys: %q", got)
	}
	if got := SigningChoice(k); got != config.SigningKeysLegacy {
		t.Errorf("legacy mode: %q", got)
	}
	// Migrated and not rotated: the legacy secret still signs, so a project made after it is in legacy mode.
	plan, err := secrets.MigrateLegacy(ref, secrets.AlgES256, now)
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = plan.Set
	if got := SigningChoice(k); got != config.SigningKeysLegacy {
		t.Errorf("migrated, legacy in use: %q", got)
	}
	for alg, want := range map[string]string{secrets.AlgES256: config.SigningKeysES256, secrets.AlgRS256: config.SigningKeysRS256} {
		k, _ := secrets.NewProjectKeys(ref, now)
		if err := k.UseNewSigningKey(ref, alg, now); err != nil {
			t.Fatal(err)
		}
		if got := SigningChoice(k); got != want {
			t.Errorf("%s in use: %q, want %q", alg, got, want)
		}
	}
}
