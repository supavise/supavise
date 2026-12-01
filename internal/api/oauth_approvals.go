package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/supavise/supavise/internal/oauth"
)

// The approvals of Studio's OAuth Apps page and the grants of the account page (spec of 2026-12):
// what an app has been allowed to do, by organization and by user. Hosted has organization-bound
// and member-bound grants and grants limited to chosen projects; Supavise has one kind, a grant of
// an app to an organization that an Owner or Administrator approved, covering every project of it
// (oauth_consent.go), so every approval has target "organization", every grant is
// "organization_bound" and no grant names projects. The legacy list (GET .../oauth/apps?type=authorized)
// stays for older dashboards.

func (s *Server) routesOAuthApprovals(add func(string, handlerFunc)) {
	add = s.oauthRoutes(add)
	const ap = "/platform/organizations/{slug}/oauth/approvals"
	add("GET "+ap, s.listOAuthApprovals)
	add("DELETE "+ap+"/{app_id}", s.deleteOAuthApproval)
	add("GET "+ap+"/{app_id}/grants", s.listOAuthApprovalGrants)
	add("GET /platform/organizations/{slug}/oauth/authorizations/{id}/preflight", s.oauthPreflight)
	add("GET /platform/profile/oauth/grants", s.listProfileOAuthGrants)
	add("DELETE /platform/profile/oauth/grants/{grant_id}", s.deleteProfileOAuthGrant)
}

// oauthGrantUUID is the id a grant has in these answers: the spec wants a UUID and a grant's own id
// is a number, so the number is the last 48 bits of a version 4 UUID that carries nothing else.
func oauthGrantUUID(id int64) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", uint64(id))
}

// oauthGrantID is the inverse of oauthGrantUUID; ok is false for any other UUID.
func oauthGrantID(u string) (int64, bool) {
	const prefix = "00000000-0000-4000-8000-"
	u = strings.ToLower(u)
	if !strings.HasPrefix(u, prefix) || len(u) != len(prefix)+12 {
		return 0, false
	}
	n, err := strconv.ParseUint(u[len(prefix):], 16, 48)
	if err != nil || n == 0 {
		return 0, false
	}
	return int64(n), true
}

// nullIfEmpty is the JSON null for "".
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func oauthEmptyLinks() map[string]any {
	return map[string]any{"first": nil, "prev": nil, "next": nil, "last": nil}
}

// listOAuthApprovals lists the apps that hold a live grant in the organization. The list is not
// paged: an organization has few apps, and links say there is no next page.
func (s *Server) listOAuthApprovals(w http.ResponseWriter, r *http.Request) error {
	org, _, err := s.oauthAppsCaller(r)
	if err != nil {
		return err
	}
	apps, err := s.oauth.ListAuthorizedApps(r.Context(), org.ID)
	if err != nil {
		return oauthAppsErr(w, err, "Organization not found")
	}
	orgs := map[int64]string{}
	data := make([]any, 0, len(apps))
	for _, it := range apps {
		grants, err := s.oauth.ListGrants(r.Context(), oauth.GrantFilter{AppID: it.App.ID, OrgID: org.ID, Live: true, Limit: 1})
		if err != nil {
			return err
		}
		var orgGrant any
		if len(grants) > 0 {
			g := grants[0].Grant
			orgGrant = map[string]any{"grant_id": oauthGrantUUID(g.ID), "approved_scopes": nonNil(it.Scopes), "approved_at": ts(g.CreatedAt)}
		}
		data = append(data, map[string]any{
			"type": "oauth_app", "id": it.App.ID,
			"attributes": map[string]any{
				"app": map[string]any{
					"name": it.App.Name, "created_by": nullIfEmpty(oauthApprovalAuthor(s, r, it.App, orgs)), "icon": nullIfEmpty(oauthAppsIcon(it.App)),
				},
				"target": "organization", "org_grant": orgGrant, "last_approved_at": ts(it.AuthorizedAt),
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "links": oauthEmptyLinks()})
	return nil
}

// oauthApprovalAuthor is the publisher's name, and nothing for a dynamically registered app, which
// the spec calls null.
func oauthApprovalAuthor(s *Server, r *http.Request, a oauth.App, orgs map[int64]string) string {
	if a.RegistrationType == oauth.RegistrationDynamic {
		return ""
	}
	return s.oauthAppsAuthor(r, a, orgs)
}

// deleteOAuthApproval ends every grant the app holds in the organization.
func (s *Server) deleteOAuthApproval(w http.ResponseWriter, r *http.Request) error {
	org, p, err := s.oauthAppsCaller(r)
	if err != nil {
		return err
	}
	id, err := oauthAppsPathID(r, "app_id", "OAuth app not found")
	if err != nil {
		return err
	}
	if _, err := s.oauth.RevokeApp(r.Context(), oauth.RevokeAppRequest{AppID: id, OrgID: org.ID, Reason: oauth.ReasonAdmin, Actor: p.UserID}); err != nil {
		return oauthAppsErr(w, err, "OAuth app not found")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listOAuthApprovalGrants lists the live grants of one app in the organization.
func (s *Server) listOAuthApprovalGrants(w http.ResponseWriter, r *http.Request) error {
	org, _, err := s.oauthAppsCaller(r)
	if err != nil {
		return err
	}
	id, err := oauthAppsPathID(r, "app_id", "OAuth app not found")
	if err != nil {
		return err
	}
	grants, err := s.oauth.ListGrants(r.Context(), oauth.GrantFilter{AppID: id, OrgID: org.ID, Live: true})
	if err != nil {
		return oauthAppsErr(w, err, "OAuth app not found")
	}
	data := make([]any, 0, len(grants))
	for _, gi := range grants {
		data = append(data, map[string]any{
			"type": "oauth_grant", "id": oauthGrantUUID(gi.Grant.ID),
			"attributes": map[string]any{
				"kind": "organization_bound", "user": nil, "projects": nil,
				"approved_scopes": nonNil(oauth.NormalizeScopes(oauth.IntersectScopes(gi.Grant.Scopes, gi.App.Scopes))), "approved_at": ts(gi.Grant.CreatedAt),
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "links": oauthEmptyLinks()})
	return nil
}

// oauthPreflight tells the consent page which grant approving the request would replace. Approving
// is open to an Owner or Administrator of the organization (the route's rule), and the approval
// itself judges scopes, so no validation failure is reported here.
func (s *Server) oauthPreflight(w http.ResponseWriter, r *http.Request) error {
	org, _, err := s.oauthAppsCaller(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		return errAuthorizationNotFound
	}
	v, err := s.oauth.Describe(r.Context(), id)
	if err != nil {
		return oauthConsentError(err)
	}
	var existing any
	grants, err := s.oauth.ListGrants(r.Context(), oauth.GrantFilter{AppID: v.AppID, OrgID: org.ID, Live: true, Limit: 1})
	if err != nil {
		return err
	}
	if len(grants) > 0 {
		g := grants[0].Grant
		existing = map[string]any{
			"grant_id": oauthGrantUUID(g.ID), "approved_scopes": nonNil(oauth.NormalizeScopes(oauth.IntersectScopes(g.Scopes, grants[0].App.Scopes))),
			"project_refs": nil, "approved_at": ts(g.CreatedAt),
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"existing_grant": existing, "validation_failure": nil})
	return nil
}

// listProfileOAuthGrants lists the live grants the signed-in user gave, across organizations.
func (s *Server) listProfileOAuthGrants(w http.ResponseWriter, r *http.Request) error {
	p := principalFrom(r.Context())
	if p == nil || p.UserID == "" {
		return errUnauthorized
	}
	grants, err := s.oauth.ListGrants(r.Context(), oauth.GrantFilter{UserID: p.UserID, Live: true})
	if err != nil {
		return err
	}
	names := map[string]string{}
	data := make([]any, 0, len(grants))
	for _, gi := range grants {
		name, ok := names[gi.OrgSlug]
		if !ok {
			name = gi.OrgSlug
			if o, err := s.orgBySlug(r.Context(), gi.OrgSlug); err == nil {
				name = o.Name
			}
			names[gi.OrgSlug] = name
		}
		data = append(data, map[string]any{
			"type": "oauth_grant", "id": oauthGrantUUID(gi.Grant.ID),
			"attributes": map[string]any{
				"app": map[string]any{
					"id": gi.App.ID, "name": gi.App.Name, "created_by": nil, "icon": nullIfEmpty(oauthAppsIcon(gi.App)),
				},
				"organization":    map[string]any{"name": name, "slug": gi.OrgSlug},
				"projects":        nil,
				"approved_scopes": nonNil(oauth.NormalizeScopes(oauth.IntersectScopes(gi.Grant.Scopes, gi.App.Scopes))),
				"approved_at":     ts(gi.Grant.CreatedAt),
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "links": oauthEmptyLinks()})
	return nil
}

// deleteProfileOAuthGrant ends one of the caller's own grants. Another user's grant, a grant that is
// gone and an id that is not a grant's are all 404.
func (s *Server) deleteProfileOAuthGrant(w http.ResponseWriter, r *http.Request) error {
	p := principalFrom(r.Context())
	if p == nil || p.UserID == "" {
		return errUnauthorized
	}
	id, ok := oauthGrantID(r.PathValue("grant_id"))
	if !ok {
		return errf(http.StatusNotFound, "OAuth grant not found")
	}
	mine, err := s.oauth.ListGrants(r.Context(), oauth.GrantFilter{ID: id, UserID: p.UserID, Live: true})
	if err != nil {
		return err
	}
	if len(mine) == 0 {
		return errf(http.StatusNotFound, "OAuth grant not found")
	}
	if err := s.oauth.RevokeGrant(r.Context(), id, oauth.ReasonUser, p.UserID); err != nil {
		return oauthAppsErr(w, err, "OAuth grant not found")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
