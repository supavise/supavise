package branching

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/secrets"
)

// A branch has keys of its own and never the parent's private keys. It gets a key of the same algorithm in use
// when the parent signs with one, and signs with its JWT secret when the parent does.
func TestBranchSigningFollowsTheParentsShape(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*secrets.ProjectKeys)
		want    string
	}{
		"legacy parent": {func(*secrets.ProjectKeys) {}, "legacy"},
		"es256 parent": {func(k *secrets.ProjectKeys) {
			if err := k.UseNewSigningKey(parentRef, secrets.AlgES256, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, "es256"},
		"rs256 parent": {func(k *secrets.ProjectKeys) {
			if err := k.UseNewSigningKey(parentRef, secrets.AlgRS256, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, "rs256"},
		"migrated and not rotated": {func(k *secrets.ProjectKeys) {
			plan, err := secrets.MigrateLegacy(parentRef, secrets.AlgES256, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			k.Signing = plan.Set
		}, "legacy"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			c.prepare(h.eng.keys[parentRef])
			b := h.create("feature", nil)
			if len(h.eng.creates) != 1 {
				t.Fatalf("creates = %d", len(h.eng.creates))
			}
			if got := h.eng.creates[0].Signing; got != c.want {
				t.Errorf("CreateRequest.Signing = %q, want %q", got, c.want)
			}
			if k := h.eng.creates[0].Keys; k != nil && k.Signing.Migrated() {
				t.Errorf("the branch %s was handed signing keys: they belong to the project they were made for", b.Ref)
			}
		})
	}
}

// Tokens inside the parent's data that a signing key of the parent made are the parent's credentials too: they
// become the branch's key of the same role, and a token of another project's key is left alone.
func TestCredentialSwapRewritesTokensOfTheParentsSigningKeys(t *testing.T) {
	parent, branch := twoKeySets(t)
	now := time.Now()
	if err := parent.UseNewSigningKey("pppppppppppppppppppp", secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	if err := branch.UseNewSigningKey("bbbbbbbbbbbbbbbbbbbb", secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	mint := func(k *secrets.ProjectKeys, role string, exp time.Time) string {
		tok, err := k.SignJWT(jwt.MapClaims{"role": role, "ref": "x", "exp": exp.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	sw := newCredentialSwap(parent, branch)

	svc := mint(parent, secrets.RoleServiceRole, now.Add(time.Hour))
	if got, labels := sw.rewrite("Bearer " + svc); got != "Bearer "+branch.ServiceRoleKey || len(labels) != 1 || labels[0] != "service_role_key" {
		t.Errorf("a token of the parent's key in use: %q %v", got, labels)
	}
	// An expired one still opens nothing but is the parent's: it is rewritten like an expired legacy key.
	expired := mint(parent, secrets.RoleAnon, now.Add(-24*time.Hour))
	if got, _ := sw.rewrite(expired); got != branch.AnonKey {
		t.Errorf("an expired token of the parent's key: %q", got)
	}
	other, _ := secrets.NewProjectKeys("cccccccccccccccccccc", now)
	if err := other.UseNewSigningKey("cccccccccccccccccccc", secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	foreign := mint(other, secrets.RoleServiceRole, now.Add(time.Hour))
	if got, labels := sw.rewrite(foreign); got != foreign || len(labels) != 0 {
		t.Errorf("a token of another project's key was rewritten: %q %v", got, labels)
	}
	// The parent's legacy keys keep being recognized next to its signing keys.
	if got, _ := sw.rewrite(parent.AnonKey); got != branch.AnonKey {
		t.Errorf("the parent's legacy anon key: %q", got)
	}
}
