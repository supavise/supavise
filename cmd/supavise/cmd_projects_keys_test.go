package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/cobra"

	"github.com/supavise/supavise/internal/secrets"
)

const (
	keysTestRef    = "abcdefghijklmnopqrst"
	keysTestSecret = "hosted-legacy-secret-0123456789-abcdefghij"
)

func writeKeyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func hostedLegacyKey(t *testing.T, secret, role string) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "supabase", "ref": "zzzzzzzzzzzzzzzzzzzz", "role": role,
		"iat": time.Now().Add(-time.Hour).Unix(), "exp": time.Now().Add(24 * time.Hour).Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProjectKeysFromFilesWithoutFilesGeneratesEverything(t *testing.T) {
	k, err := projectKeysFromFiles(keysTestRef, time.Now(), "", "", "")
	if err != nil || k != nil {
		t.Fatalf("keys = %v, err = %v: Create must generate the credentials itself", k, err)
	}
}

func TestProjectKeysFromFilesKeepsTheSecret(t *testing.T) {
	// A file written by an editor or `echo` ends in a line break.
	for _, content := range []string{keysTestSecret, keysTestSecret + "\n", keysTestSecret + "\r\n"} {
		k, err := projectKeysFromFiles(keysTestRef, time.Now(), writeKeyFile(t, content), "", "")
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if k.JWTSecret != keysTestSecret {
			t.Fatalf("%q: JWTSecret = %q", content, k.JWTSecret)
		}
		// The project's own legacy keys verify under it and name the project.
		claims, err := secrets.ParseHS256(k.ServiceRoleKey, keysTestSecret)
		if err != nil || claims["ref"] != keysTestRef || claims["role"] != secrets.RoleServiceRole {
			t.Fatalf("service_role key: %v %v", claims, err)
		}
		// Everything else is new.
		if k.DBPassword == "" || k.PublishableKey == "" || k.SecretKey == "" || k.PGSodiumRootKey == "" {
			t.Fatalf("credentials not generated: %+v", k)
		}
	}
}

func TestProjectKeysFromFilesKeepsGivenKeysAsTheyAre(t *testing.T) {
	anon, svc := hostedLegacyKey(t, keysTestSecret, secrets.RoleAnon), hostedLegacyKey(t, keysTestSecret, secrets.RoleServiceRole)
	k, err := projectKeysFromFiles(keysTestRef, time.Now(), writeKeyFile(t, keysTestSecret), writeKeyFile(t, anon+"\n"), writeKeyFile(t, svc))
	if err != nil {
		t.Fatal(err)
	}
	if k.AnonKey != anon || k.ServiceRoleKey != svc {
		t.Fatal("the keys of the files were not kept byte for byte")
	}
	// One key alone is fine; the other stays the project's own.
	k, err = projectKeysFromFiles(keysTestRef, time.Now(), writeKeyFile(t, keysTestSecret), writeKeyFile(t, anon), "")
	if err != nil || k.AnonKey != anon || k.ServiceRoleKey == svc {
		t.Fatalf("anon only: %v", err)
	}
}

func TestProjectKeysFromFilesRefusals(t *testing.T) {
	secretFile := writeKeyFile(t, keysTestSecret)
	otherAnon := hostedLegacyKey(t, "another-secret-0123456789-abcdefghijklmnop", secrets.RoleAnon)
	svc := hostedLegacyKey(t, keysTestSecret, secrets.RoleServiceRole)
	missing := filepath.Join(t.TempDir(), "nope")
	cases := []struct {
		name                string
		secret, anon, svcFl string
		want                string
	}{
		{"keys without a secret", "", writeKeyFile(t, svc), "", "need --jwt-secret-file"},
		{"missing secret file", missing, "", "", "--jwt-secret-file"},
		{"short secret", writeKeyFile(t, "too-short"), "", "", "at least 32"},
		{"empty secret file", writeKeyFile(t, ""), "", "", "at least 32"},
		{"secret with trailing space", writeKeyFile(t, keysTestSecret+" \n"), "", "", "end with a space"},
		{"file reference", writeKeyFile(t, "@"+strings.Repeat("a", 40)), "", "", "PostgREST"},
		{"anon key of another secret", secretFile, writeKeyFile(t, otherAnon), "", "--anon-key-file"},
		{"service key in the anon file", secretFile, writeKeyFile(t, svc), "", "role"},
		{"missing key file", secretFile, "", missing, "--service-role-key-file"},
	}
	for _, c := range cases {
		k, err := projectKeysFromFiles(keysTestRef, time.Now(), c.secret, c.anon, c.svcFl)
		if err == nil || !strings.Contains(err.Error(), c.want) || k != nil {
			t.Errorf("%s: keys %v, err %v, want an error containing %q", c.name, k, err, c.want)
		}
	}
}

func genKeyFile(t *testing.T, alg string) (path string, rec secrets.SigningKeyRecord) {
	t.Helper()
	rec, err := secrets.GenerateSigningKey(keysTestRef, alg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return writeKeyFile(t, string(rec.PrivateJWK)), rec
}

func TestSigningKeyFromFile(t *testing.T) {
	for _, alg := range []string{secrets.AlgES256, secrets.AlgRS256} {
		path, gen := genKeyFile(t, alg)
		rec, err := signingKeyFromFile(keysTestRef, path, time.Now())
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		if rec.Algorithm != alg || rec.ID != gen.ID {
			t.Errorf("%s: imported %s %s, want the key's own kid %s", alg, rec.Algorithm, rec.ID, gen.ID)
		}
		// It makes a project's first key in use, with the legacy secret kept previously used.
		k, err := secrets.NewProjectKeys(keysTestRef, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := k.UseSigningKey(keysTestRef, rec, time.Now()); err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		if k.Signing.InUse().ID != rec.ID || k.Signing.Legacy().Status != secrets.SigningPreviouslyUsed {
			t.Errorf("%s: the key is not in use with the legacy secret previously used", alg)
		}
	}
	for name, c := range map[string]struct{ content, want string }{
		"not json":        {"nope", "not a JSON object"},
		"no kty":          {`{"alg":""}`, "kty"},
		"public key only": {`{"kty":"EC","crv":"P-256","x":"AA","y":"AA"}`, "--signing-key-file"},
		"EdDSA":           {`{"kty":"OKP","crv":"Ed25519","x":"AA","d":"AA"}`, "EdDSA signing keys are not available"},
	} {
		if _, err := signingKeyFromFile(keysTestRef, writeKeyFile(t, c.content), time.Now()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error containing %q", name, err, c.want)
		}
	}
	if _, err := signingKeyFromFile(keysTestRef, filepath.Join(t.TempDir(), "nope"), time.Now()); err == nil || !strings.Contains(err.Error(), "--signing-key-file") {
		t.Errorf("missing file: %v", err)
	}
}

func TestAlgorithmOfJWK(t *testing.T) {
	for in, want := range map[string]string{
		`{"kty":"EC","crv":"P-256"}`:         secrets.AlgES256,
		`{"kty":"RSA"}`:                      secrets.AlgRS256,
		`{"kty":"oct","k":"x"}`:              secrets.AlgHS256,
		`{"kty":"RSA","alg":"RS256"}`:        secrets.AlgRS256,
		`{"kty":"EC","alg":"ES256","d":"x"}`: secrets.AlgES256,
	} {
		if got, err := algorithmOfJWK([]byte(in)); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
}

// trustedKeysFromFile takes the Management API's list as `curl .../signing-keys` saved it, or a JWKS, and leaves out
// what hosted cannot give: revoked keys, the legacy secret and shared secrets have no public key to trust.
func TestTrustedKeysFromFile(t *testing.T) {
	_, a := genKeyFile(t, secrets.AlgES256)
	_, b := genKeyFile(t, secrets.AlgRS256)
	_, c := genKeyFile(t, secrets.AlgES256)
	list := `{"keys":[
	  {"id":"` + a.ID + `","algorithm":"ES256","status":"in_use","public_jwk":` + string(a.PublicJWK) + `},
	  {"id":"` + b.ID + `","algorithm":"RS256","status":"previously_used","public_jwk":` + string(b.PublicJWK) + `},
	  {"id":"` + c.ID + `","algorithm":"ES256","status":"revoked","public_jwk":` + string(c.PublicJWK) + `},
	  {"id":"3e0d1b6a-6b4f-4a5b-9d0e-0c1d2e3f4a5b","algorithm":"HS256","status":"previously_used","public_jwk":null}]}`
	keys, err := trustedKeysFromFile(writeKeyFile(t, list))
	if err != nil || len(keys) != 2 {
		t.Fatalf("list: %d keys, %v", len(keys), err)
	}
	keys, err = trustedKeysFromFile(writeKeyFile(t, `{"keys":[`+string(a.PublicJWK)+`]}`))
	if err != nil || len(keys) != 1 {
		t.Fatalf("jwks: %d keys, %v", len(keys), err)
	}
	for name, c := range map[string]struct{ content, want string }{
		"not a list":        {`{"x":1}`, `{"keys"`},
		"private key":       {`{"keys":[` + string(a.PrivateJWK) + `]}`, "private material"},
		"nothing to trust":  {`{"keys":[{"id":"x","status":"revoked","public_jwk":null}]}`, "no public key to trust"},
		"key not an object": {`{"keys":[1]}`, "not an object"},
	} {
		if _, err := trustedKeysFromFile(writeKeyFile(t, c.content)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error containing %q", name, err, c.want)
		}
	}
}

func TestSigningKeysCommandTree(t *testing.T) {
	var sk *cobra.Command
	for _, c := range projectsCmd.Commands() {
		if c.Name() == "signing-keys" {
			sk = c
		}
	}
	if sk == nil {
		t.Fatal("projects has no signing-keys command")
	}
	have := map[string]bool{}
	for _, c := range sk.Commands() {
		have[c.Name()] = true
	}
	for _, name := range []string{"list", "migrate", "create", "rotate", "standby", "previously-used", "revoke", "delete", "trust", "export-jwks"} {
		if !have[name] {
			t.Errorf("signing-keys has no %s command", name)
		}
	}
	for _, c := range projectsCmd.Commands() {
		if c.Name() != "create" {
			continue
		}
		for _, f := range []string{"signing-keys", "signing-key-file", "trusted-jwks-file"} {
			if c.Flags().Lookup(f) == nil {
				t.Errorf("projects create has no --%s", f)
			}
		}
	}
}
