package api

import (
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/secrets"
)

// serviceTokenTTL is how long a service_role token the API makes for its own calls lives. A call takes
// seconds; the token is made for each request.
const serviceTokenTTL = 10 * time.Minute

// serviceKey is the service_role bearer the API presents to a project's own services (GoTrue, PostgREST,
// Storage on loopback, not through the proxy). While the legacy JWT secret is trusted it is the project's
// legacy service_role key, which every service accepts. Once the legacy secret is revoked that key is
// dead, so the API signs a short-lived one with the key in use. A failure to sign returns the legacy key,
// which then fails visibly at the service instead of here.
func serviceKey(k *secrets.ProjectKeys, ref string, now time.Time) string {
	if k.Signing.LegacyTrusted() {
		return k.ServiceRoleKey
	}
	tok, err := k.SignJWT(jwt.MapClaims{
		"iss": "supabase", "ref": ref, "role": secrets.RoleServiceRole,
		"iat": now.Unix(), "exp": now.Add(serviceTokenTTL).Unix(),
	})
	if err != nil {
		return k.ServiceRoleKey
	}
	return tok
}
