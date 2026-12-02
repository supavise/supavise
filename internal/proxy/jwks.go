package proxy

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/supavise/supavise/internal/registry"
)

// jwksMaxAge is the Cache-Control max-age of the JWKS, as GoTrue sends it and the hosted docs describe
// (clients and an edge cache hold it for about ten minutes; Supabase's own services never use the cache,
// so a revoked key stops working at once for them).
const jwksMaxAge = 600

// serveJWKS answers GET /auth/v1/.well-known/jwks.json of a project from the registry's signing keys,
// in every mode and whatever the state of GoTrue: the answer is the public half of every key that is in
// use, standby or previously used (secrets.SigningSet.PublicJWKS), and {"keys":[]} for a project with no
// asymmetric key (legacy mode, or a migrated project that still signs with the legacy secret and whose
// standby key does not exist yet). A shared secret is never listed, a revoked key is gone, and no private
// member is ever there (the set's builders do not emit one). The registry is the source of truth: GoTrue
// serves the keys it was given, which lag a change by a reload, and is down while it restarts, and a
// verifier that cannot fetch the keys cannot verify.
//
// The other discovery documents (/.well-known/openid-configuration and oauth-authorization-server) stay
// GoTrue's: they describe what its OAuth server offers (endpoints, scopes, dynamic registration, and a
// 404 for oauth-authorization-server while the OAuth server is off), none of which the registry holds, and
// they carry no key material: jwks_uri points at this document.
func (s *Server) serveJWKS(w http.ResponseWriter, r *http.Request, ref string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return
	}
	k, err := s.table.projectKeys(r.Context(), ref)
	switch {
	case errors.Is(err, registry.ErrNotFound):
		writeJSON(w, http.StatusNotFound, "Project not found")
		return
	case err != nil:
		s.log.Error("proxy: loading project keys for the JWKS", "ref", ref, "err", err)
		writeJSON(w, http.StatusServiceUnavailable, "Project credentials are unavailable")
		return
	case k.SigningErr != nil:
		// A partial key set would publish a partial JWKS, and a verifier would then refuse good tokens.
		s.log.Error("proxy: the project's signing keys cannot be read", "ref", ref, "err", k.SigningErr)
		writeJSON(w, http.StatusServiceUnavailable, "Project credentials are unavailable")
		return
	}
	body := k.Signing.PublicJWKS()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "public, max-age="+strconv.Itoa(jwksMaxAge))
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
