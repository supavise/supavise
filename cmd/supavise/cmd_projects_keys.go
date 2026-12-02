package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/supavise/supavise/internal/secrets"
)

// A project moved from hosted Supabase keeps its app working when it keeps the JWT secret:
// GoTrue, PostgREST, Realtime and Storage then accept the anon and service_role keys the app
// already holds. Hosted has no create-time way to choose the secret (its dashboard changes it
// afterwards, which Supavise serves too), so `projects create` reads it from a file. The proxy
// accepts a legacy key whose ref claim is the project's own, so create the project with the
// hosted project's ref (--ref), or give the two keys with --anon-key-file and
// --service-role-key-file to have them accepted whatever the ref.

// projectKeysFromFiles is the credential set of a project that keeps a JWT secret, and the
// legacy keys when files for them are given. It returns nil keys when none is given, so that
// Create generates everything. Passwords, the opaque keys and the pgsodium key are always new.
func projectKeysFromFiles(ref string, now time.Time, secretFile, anonFile, serviceFile string) (*secrets.ProjectKeys, error) {
	if secretFile == "" {
		if anonFile != "" || serviceFile != "" {
			return nil, fmt.Errorf("--anon-key-file and --service-role-key-file need --jwt-secret-file: the keys must verify under the secret")
		}
		return nil, nil
	}
	b, err := os.ReadFile(secretFile)
	if err != nil {
		return nil, fmt.Errorf("--jwt-secret-file: %w", err)
	}
	// The line break an editor or `echo` adds is not part of the secret; anything else is.
	secret := strings.TrimRight(string(b), "\r\n")
	if err := secrets.CheckJWTSecret(secret); err != nil {
		return nil, fmt.Errorf("--jwt-secret-file %s: %w", secretFile, err)
	}
	k, err := secrets.NewProjectKeysWithSecret(ref, secret, now)
	if err != nil {
		return nil, err
	}
	for _, f := range []struct{ flag, path, role string }{
		{"--anon-key-file", anonFile, secrets.RoleAnon},
		{"--service-role-key-file", serviceFile, secrets.RoleServiceRole},
	} {
		if f.path == "" {
			continue
		}
		kb, err := os.ReadFile(f.path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.flag, err)
		}
		if err := k.UseLegacyKey(f.role, string(kb)); err != nil {
			return nil, fmt.Errorf("%s %s: %w", f.flag, f.path, err)
		}
	}
	return k, nil
}

// signingKeyFromFile reads the private JWK that is to be a new project's first key in use (--signing-key-file;
// the output of `supabase gen signing-key` works). The algorithm is the key's own alg, or follows its type.
func signingKeyFromFile(ref, path string, now time.Time) (secrets.SigningKeyRecord, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return secrets.SigningKeyRecord{}, fmt.Errorf("--signing-key-file: %w", err)
	}
	alg, err := algorithmOfJWK(b)
	if err != nil {
		return secrets.SigningKeyRecord{}, fmt.Errorf("--signing-key-file %s: %w", path, err)
	}
	rec, err := secrets.ImportSigningKey(ref, alg, b, nil, now)
	if err != nil {
		return secrets.SigningKeyRecord{}, fmt.Errorf("--signing-key-file %s: %w", path, err)
	}
	return rec, nil
}

// algorithmOfJWK is the signing algorithm of a JWK: its alg member, or ES256 for an EC key, RS256 for an RSA key
// and HS256 for a shared secret.
func algorithmOfJWK(raw []byte) (string, error) {
	var j struct {
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		Crv string `json:"crv"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return "", fmt.Errorf("not a JSON object: %w", err)
	}
	if j.Alg != "" {
		return j.Alg, nil
	}
	switch j.Kty {
	case "EC":
		return secrets.AlgES256, nil
	case "RSA":
		return secrets.AlgRS256, nil
	case "oct":
		return secrets.AlgHS256, nil
	case "OKP":
		return secrets.AlgEdDSA, nil
	}
	return "", fmt.Errorf("a signing key must have a kty (EC, RSA or oct)")
}

// trustedKeysFromFile reads the public keys of a project that is moved from hosted Supabase: the Management
// API's list ({"keys": [{"id", "algorithm", "status", "public_jwk", ...}]}), whose keys are taken unless revoked or
// without a public key (the legacy secret and HS256 keys have none), or a JWKS ({"keys": [<jwk>]}). Each is
// checked as a public key before anything is created.
func trustedKeysFromFile(path string) ([]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--trusted-jwks-file: %w", err)
	}
	var in struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(b, &in); err != nil || in.Keys == nil {
		return nil, fmt.Errorf("--trusted-jwks-file %s: expected {\"keys\": [...]}", path)
	}
	var out []json.RawMessage
	for i, k := range in.Keys {
		var e struct {
			Status    string          `json:"status"`
			PublicJWK json.RawMessage `json:"public_jwk"`
			Kty       string          `json:"kty"`
		}
		if err := json.Unmarshal(k, &e); err != nil {
			return nil, fmt.Errorf("--trusted-jwks-file %s: key %d is not an object", path, i+1)
		}
		jwk := json.RawMessage(k)
		if e.Kty == "" {
			// The Management API's shape.
			if e.Status == string(secrets.SigningRevoked) || len(e.PublicJWK) == 0 || string(e.PublicJWK) == "null" {
				continue
			}
			jwk = e.PublicJWK
		}
		if _, err := secrets.ImportPublicKey("", jwk, nil, time.Now()); err != nil {
			return nil, fmt.Errorf("--trusted-jwks-file %s: key %d: %w", path, i+1, err)
		}
		out = append(out, jwk)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--trusted-jwks-file %s holds no public key to trust (revoked keys, the legacy secret and HS256 keys have none)", path)
	}
	return out, nil
}
