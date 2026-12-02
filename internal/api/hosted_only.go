package api

import (
	"net/http"
)

// Studio calls that hosted answers and that have no meaning on a node, or that a node cannot do. Each
// answers what is true, as unsupported.go does: a list is empty, one thing by id does not exist and a
// change is refused with the reason, in the status the dashboard shows as the mutation's error
// (4xx, which Studio does not retry). A stub would answer success for a webhook that never fires.
// docs/reference/studio-platform-calls.md lists them under "Hosted features this server refuses".

const webhooksMsg = "Supavise does not deliver platform webhooks: a node has no service that sends project or organization events to a URL."

func (s *Server) routesHostedOnly(add func(string, handlerFunc)) {
	// Platform webhooks (the "platform-webhooks" feature preview of Studio): endpoints and their
	// deliveries, for a project and for an organization.
	for _, scope := range []string{"/v2/projects/{ref}", "/v2/organizations/{slug}"} {
		w := scope + "/webhooks"
		add("GET "+w+"/endpoints", s.emptyPage(scope))
		add("GET "+w+"/endpoints/{id}/deliveries", s.emptyPage(scope))
		add("POST "+w+"/endpoints", s.refuseIn(scope, http.StatusBadRequest, webhooksMsg))
		add("PATCH "+w+"/endpoints/{id}", s.refuseIn(scope, http.StatusBadRequest, webhooksMsg))
		add("DELETE "+w+"/endpoints/{id}", s.refuseIn(scope, http.StatusNotFound, "Webhook endpoint not found."))
		add("GET "+w+"/endpoints/{id}", s.refuseIn(scope, http.StatusNotFound, "Webhook endpoint not found."))
		add("POST "+w+"/endpoints/{id}/test", s.refuseIn(scope, http.StatusBadRequest, webhooksMsg))
		add("GET "+w+"/deliveries/{id}", s.refuseIn(scope, http.StatusNotFound, "Webhook delivery not found."))
		add("POST "+w+"/deliveries/{id}/retry", s.refuseIn(scope, http.StatusBadRequest, webhooksMsg))
	}

	// URL-signing keys of Storage: a project signs these URLs with its JWT secret, not with the Auth signing
	// keys (signing_keys.go), so there is none to list, rotate or turn off. Storage v1.102.0 does have
	// the key operations (src/http/routes/admin/jwks.ts: list, add, toggle, swap standby), but they
	// belong to its multi-tenant admin server (start/server.ts starts it only when MULTI_TENANT is
	// set, and every route takes a tenantId), and a node runs one single-tenant Storage per project.
	add("GET /platform/storage/{ref}/jwks", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := s.loadProject(r.Context(), r.PathValue("ref")); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		return nil
	})
	for _, m := range []string{"POST /platform/storage/{ref}/jwks/url-signing/standby", "POST /platform/storage/{ref}/jwks/url-signing/standby/{kid}/swap", "PUT /platform/storage/{ref}/jwks/{kid}"} {
		add(m, s.refuse(http.StatusBadRequest, "Supavise projects sign Storage URLs with the legacy JWT secret, so URL signing keys are not available."))
	}

	// Bucket lifecycle rules expire the old versions of an object; Storage on a node keeps no object versions.
	// Reading says there are no rules, which is true; deleting them is a no-op that cannot fail; setting one is refused.
	lifecycle := "/platform/storage/{ref}/buckets/{id}/lifecycle"
	add("GET "+lifecycle, func(w http.ResponseWriter, r *http.Request) error {
		if _, err := s.loadProject(r.Context(), r.PathValue("ref")); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"rules": []any{}})
		return nil
	})
	add("DELETE "+lifecycle, func(w http.ResponseWriter, r *http.Request) error {
		if _, err := s.loadProject(r.Context(), r.PathValue("ref")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusOK)
		return nil
	})
	add("PUT "+lifecycle, s.refuse(http.StatusBadRequest, "Supavise does not keep object versions, so a bucket has no lifecycle rules to expire them."))

	// Network restrictions: the node's firewall is the host's, and no setting of a project reaches it.
	add("POST /v1/projects/{ref}/network-restrictions/review", s.refuse(http.StatusBadRequest,
		"Supavise has no network restrictions to review: a project's database accepts the connections that the node's firewall lets through."))

	// The survey that follows creating an organization on hosted is analytics for its growth team; hosted
	// answers 204 and nothing depends on it.
	add("POST /platform/organizations/onboarding-survey", func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// refuseIn is refuse for a route of a project or an organization: the scope's project or organization
// must exist first.
func (s *Server) refuseIn(scope string, status int, msg string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if err := s.scopeExists(r, scope); err != nil {
			return err
		}
		return errf(status, "%s", msg)
	}
}

func (s *Server) scopeExists(r *http.Request, scope string) error {
	if slug := r.PathValue("slug"); slug != "" {
		_, err := s.orgBySlug(r.Context(), slug)
		return err
	}
	_, err := s.loadProject(r.Context(), r.PathValue("ref"))
	return err
}

// emptyPage answers a JSON:API list that has no entries.
func (s *Server) emptyPage(scope string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if err := s.scopeExists(r, scope); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}, "links": map[string]any{"first": nil, "prev": nil, "next": nil, "last": nil}})
		return nil
	}
}
