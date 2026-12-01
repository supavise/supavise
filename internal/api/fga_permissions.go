package api

import (
	"net/http"
	"sort"
	"strings"

	"github.com/supavise/supavise/internal/api/fga"
	"github.com/supavise/supavise/internal/members"
)

// FGA permission ids for Studio.
//
// Studio's useGrant (apps/studio/lib/grants.ts) turns a control on only when the permission list
// of GET /platform/profile/permissions/v2 holds every id of one group of fgaRequirements[
// "METHOD /path"], on the organization or on the project. Hosted derives the ids from a
// relationship store; Supavise has no such store and one authorization rule per route
// (authz.go), which is what the server enforces. So the ids are computed from the rules: an id
// is granted when a route that Studio lists it for is allowed to the role by the same
// routeNeed that guards the route. The rules are the only source, so what Studio shows cannot
// drift from what the server accepts.
//
// Three kinds of key feed it:
//
//   - the keys of the vendored fga-requirements.ts (internal/api/fga), the ones Studio's
//     useGrant asks about;
//   - fgaRepresentatives: ids that Studio checks by name (billing_read, project_snippets_write,
//     auth_users_write, ...) and that name no key in that file; each is the permission of one
//     route that does what the id names;
//   - fgaServerRules: ids whose meaning is narrower than their route, because a handler checks
//     more than the route table can (a branch with data, a write query, the secret keys).
//
// A role's ids are the union over the keys it is allowed. One id can be listed for several routes
// whose rules differ (hosted gives them one meaning); the union grants it when any of them is
// allowed, and TestFGAIdsAreNeverMoreThanTheServerAllows names the keys where Studio's check then
// passes for a route the server refuses.

// fgaRepresentative is a route whose rule stands for an id that no key of fga-requirements.ts names.
type fgaRepresentative struct{ id, key string }

// fgaRepresentatives cover the rest of the ids of hosted's scoped-token enum
// (CreateScopedAccessTokenBody of the platform spec). The keys need not be operations of the specs;
// they are looked up in the route table like any request.
var fgaRepresentatives = []fgaRepresentative{
	{"audit_logs_read", "GET /platform/organizations/{slug}/audit"},
	{"auth_hooks_read", "GET /platform/auth/{ref}/config"},
	{"auth_hooks_write", "PATCH /platform/auth/{ref}/config/hooks"},
	{"auth_users_read", "GET /platform/auth/{ref}/users"},
	{"auth_users_write", "POST /platform/auth/{ref}/users"},
	{"billing_read", "GET /platform/organizations/{slug}/billing/subscription"},
	{"billing_write", "PUT /platform/organizations/{slug}/billing/subscription"},
	{"database_webhooks_config_read", "GET /platform/pg-meta/{ref}/triggers"},
	{"environment_secrets_read", "GET /v2/projects/{ref}/environments/{environment}/secrets"},
	{"environment_secrets_write", "PUT /v2/projects/{ref}/environments/{environment}/secrets/{name}"},
	{"environment_variables_read", "GET /v2/projects/{ref}/environments/{environment}/variables"},
	{"environment_variables_write", "PUT /v2/projects/{ref}/environments/{environment}/variables/{name}"},
	{"infra_read_replicas_read", "GET /platform/projects/{ref}/databases"},
	{"organization_config_read", "GET /platform/organizations/{slug}"},
	{"organization_config_write", "PATCH /platform/organizations/{slug}"},
	{"platform_webhooks_organization_read", "GET /v2/organizations/{slug}/webhooks/endpoints"},
	{"platform_webhooks_organization_write", "POST /v2/organizations/{slug}/webhooks/endpoints"},
	{"platform_webhooks_projects_read", "GET /v2/projects/{ref}/webhooks/endpoints"},
	{"platform_webhooks_projects_write", "POST /v2/projects/{ref}/webhooks/endpoints"},
	{"project_operations_write", "POST /v1/projects/{ref}/restart"},
	{"project_snippets_read", "GET /platform/projects/{ref}/content"},
	{"project_snippets_write", "POST /platform/projects/{ref}/content"},
}

// fgaServerRule is a check a handler makes on top of the route's rule, for an id whose meaning is
// that handler's. It is ANDed with the routes' answer.
type fgaServerRule func(a *members.Access, org members.OrgRef, ref string) bool

var fgaServerRules = map[string]fgaServerRule{
	// A branch with data, the production branch's Git branch and a reset of one are the Owner or
	// Administrator's: requireBranchData and requireProductionBranch need the right to update the
	// project's settings. Reading a branch is open to anyone who reads the project.
	"branching_production_create": canUpdateProject,
	"branching_production_write":  canUpdateProject,
	"branching_production_delete": canUpdateProject,
	// A write query through pg-meta runs as the database owner only for a caller who may insert
	// (canWriteSQL); anyone else's statements run as the read-only role.
	"database_write": func(a *members.Access, org members.OrgRef, ref string) bool {
		return a.Can(org, ref, members.ActSQLInsert, members.ResAny, nil)
	},
	// Revealing an API key's secret is reading the service key and the JWT secret (canReadSecrets).
	"api_gateway_keys_secret_read": func(a *members.Access, org members.OrgRef, ref string) bool {
		return a.Can(org, ref, members.ActRead, members.ResServiceKeys, nil) && a.Can(org, ref, members.ActRead, members.ResJWTSecret, nil)
	},
}

func canUpdateProject(a *members.Access, org members.OrgRef, ref string) bool {
	return a.Can(org, ref, members.ActUpdate, P, nil)
}

// fgaSelfRules answer for routes whose rule is "the handler decides" (needSelf): the check the
// handler makes with the role of its target taken as a Developer's, the lowest role anyone can
// invite or assign, so that the answer says whether the caller manages members at all.
var fgaSelfRules = map[string]func(a *members.Access, org members.OrgRef) bool{
	"POST /platform/organizations/{slug}/members/invitations":        canInvite,
	"POST /v2/organizations/{slug}/members/invitations":              canInvite,
	"DELETE /platform/organizations/{slug}/members/invitations/{id}": canRevokeInvite,
	"DELETE /v2/organizations/{slug}/members/invitations":            canRevokeInvite,
	"DELETE /v2/organizations/{slug}/members/{user_id}": func(a *members.Access, org members.OrgRef) bool {
		return a.CanRole(org, members.ActDelete, members.ResSubjectRoles, int64(members.RoleDeveloper))
	},
	"PATCH /v2/organizations/{slug}/members/{user_id}/roles": func(a *members.Access, org members.OrgRef) bool {
		return a.CanRole(org, members.ActCreate, members.ResSubjectRoles, int64(members.RoleDeveloper))
	},
	// Creating a project is checked in the organization named in the body.
	"POST /v1/projects": func(a *members.Access, org members.OrgRef) bool {
		return a.Can(org, "", members.ActCreate, members.ResProjects, nil)
	},
}

func canInvite(a *members.Access, org members.OrgRef) bool {
	return a.CanRole(org, members.ActCreate, members.ResUserInvites, int64(members.RoleDeveloper))
}

func canRevokeInvite(a *members.Access, org members.OrgRef) bool {
	return a.CanRole(org, members.ActDelete, members.ResUserInvites, int64(members.RoleDeveloper))
}

// fgaKey is one route and the ids its rule grants.
type fgaKey struct {
	method, path string
	// groups are the OR of AND groups of the requirement; a representative has one id.
	groups [][]string
	// project reports a path with a project in it: its rule is checked on the project.
	project bool
}

// fgaKeys are the routes the ids are computed from, in a fixed order.
var fgaKeys = buildFGAKeys()

func buildFGAKeys() []fgaKey {
	f := fga.Load()
	var out []fgaKey
	keys := make([]string, 0, len(f.Requirements))
	for k := range f.Requirements {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, newFGAKey(k, f.Requirements[k]))
	}
	for _, r := range fgaRepresentatives {
		out = append(out, newFGAKey(r.key, [][]string{{r.id}}))
	}
	return out
}

func newFGAKey(key string, groups [][]string) fgaKey {
	method, path, _ := strings.Cut(key, " ")
	return fgaKey{method: method, path: path, groups: groups,
		project: strings.Contains(path, "{ref}") || strings.Contains(path, "{branch_id_or_ref}")}
}

// sampleRef stands for the project of an organization-level evaluation of a project route: the
// route's rule needs a ref to build the request, and with no ref only the organization-wide entries
// of the role count.
const sampleRef = "aaaaaaaaaaaaaaaaaaaa"

// allows reports whether the caller may call the key's route on ref ("" for the organization as a
// whole), by the rule authorize applies to it.
func (k fgaKey) allows(a *members.Access, org members.OrgRef, ref string) bool {
	if rule, ok := fgaSelfRules[k.method+" "+k.path]; ok {
		return rule(a, org)
	}
	n := routeNeed(k.method, k.path)
	if n.kind == needAny {
		return true
	}
	path := k.path
	rr, err := http.NewRequest(k.method, "http://fga.invalid/", nil)
	if err != nil {
		return false
	}
	pathRef := ref
	if pathRef == "" {
		pathRef = sampleRef
	}
	for _, name := range pathVars(k.path) {
		v := "x"
		if name == "ref" || name == "branch_id_or_ref" {
			v = pathRef
		}
		rr.SetPathValue(name, v)
		path = strings.Replace(path, "{"+name+"}", v, 1)
	}
	rr.URL.Path = path
	switch {
	case k.project:
		if n.kind == needSelf || n.kind == needOwner {
			n = chk(members.ActRead, P)
		}
		return a.Can(org, ref, n.action, n.res(rr), n.data())
	case strings.Contains(k.path, "organizations/{slug}"):
		if n.kind == needSelf || n.kind == needOwner {
			n = chk(members.ActRead, O)
		}
		return a.Can(org, "", n.action, n.res(rr), n.data())
	}
	// A route with no project or organization in it: the middleware asks for the role in some
	// organization; for this organization that is the caller's role here.
	switch n.kind {
	case needOwner:
		return a.OrgRole(org.ID) == members.RoleOwner
	case needOperator:
		r := a.OrgRole(org.ID)
		return r == members.RoleOwner || r == members.RoleAdministrator
	case needSelf:
		return true
	}
	return false
}

// pathVars lists the {name} placeholders of a path template.
func pathVars(p string) []string {
	var out []string
	for {
		i := strings.IndexByte(p, '{')
		if i < 0 {
			return out
		}
		j := strings.IndexByte(p[i:], '}')
		if j < 0 {
			return out
		}
		out = append(out, p[i+1:i+j])
		p = p[i+j+1:]
	}
}

// fgaStricterKeys are routes whose rule is stricter than the id Studio checks for them, left out of
// the computation of that id. Counting them would withhold an id that every other route listing it
// allows (database_read from a Read-only member because a GraphQL POST can mutate, for example).
// For these routes Studio's check can pass where the server refuses; the server's answer stands.
var fgaStricterKeys = map[string]string{
	"POST /platform/projects/{ref}/api/graphql":           "a GraphQL POST can mutate, so it needs the right to write; database_read is the id of the read-only table browser",
	"GET /platform/oauth/authorizations/{id}":             "the consent page is the Owner's or Administrator's; organization_admin_read is the id of listing apps and installations",
	"POST /platform/projects/{ref}/wake":                  "waking a paused project is an Administrator's; project_admin_read is the id of reading the project",
	"POST /v2/projects/{ref}/transfers":                   "moving a project is the Owner's; organization_admin_write is the id of managing the organization's apps",
	"POST /v1/organizations/{slug}/project-claim/{token}": "claiming a project into an organization is the Owner's; see the transfers route",
}

// fgaDecisive classifies a key: a route open to every signed-in user, or one whose handler decides,
// says nothing about a role, so it neither grants nor withholds an id.
func (k fgaKey) decisive() bool {
	if _, ok := fgaStricterKeys[k.method+" "+k.path]; ok {
		return false
	}
	if _, ok := fgaSelfRules[k.method+" "+k.path]; ok {
		return true
	}
	switch routeNeed(k.method, k.path).kind {
	case needAny, needSelf:
		return false
	}
	return true
}

// fgaIDs returns the FGA permission ids the caller holds in org, on ref when it is not empty.
// With ref empty a project route counts only through an organization-wide role; with a ref the
// project-scoped entries of that project take over, as Check says, and only project routes count.
//
// An id that is the whole of a group for some routes (the usual case) is granted when the caller
// is allowed every one of those routes: hosted gives an id one meaning, so a caller who may not do
// everything it stands for does not hold it. An id that only ever appears next to others in a
// group (project_admin_write with database_write for the warehouse routes) is granted when any
// route listing it is allowed; the routes' own ids decide the rest, as Studio needs the whole group.
func fgaIDs(a *members.Access, org members.OrgRef, ref string) []string {
	solo := map[string][]bool{}  // id -> allowed? of each decisive route it stands alone for
	group := map[string][]bool{} // id -> allowed? of each decisive route that lists it with others
	open := map[string]bool{}    // ids of routes open to every user
	for _, k := range fgaKeys {
		if ref != "" && !k.project {
			continue
		}
		if !k.decisive() {
			if routeNeed(k.method, k.path).kind == needAny {
				for _, g := range k.groups {
					for _, id := range g {
						open[id] = true
					}
				}
			}
			continue
		}
		ok := k.allows(a, org, ref)
		for _, g := range k.groups {
			for _, id := range g {
				if len(g) == 1 {
					solo[id] = append(solo[id], ok)
				} else {
					group[id] = append(group[id], ok)
				}
			}
		}
	}
	all := func(v []bool) bool {
		for _, x := range v {
			if !x {
				return false
			}
		}
		return len(v) > 0
	}
	any := func(v []bool) bool {
		for _, x := range v {
			if x {
				return true
			}
		}
		return false
	}
	got := map[string]bool{}
	for id, v := range solo {
		if all(v) {
			got[id] = true
		}
	}
	for id, v := range group {
		if _, hasSolo := solo[id]; !hasSolo && any(v) {
			got[id] = true
		}
	}
	for id := range open {
		if _, decided := solo[id]; !decided {
			if _, decided := group[id]; !decided {
				got[id] = true
			}
		}
	}
	for id := range got {
		if rule, ok := fgaServerRules[id]; ok && !rule(a, org, ref) {
			delete(got, id)
		}
	}
	out := make([]string, 0, len(got))
	for id := range got {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// fgaOrgIDs are the ids to report on the organization. A member who holds both an
// organization-wide role and project-scoped roles (a transient state: Studio assigns the scoped
// role first and removes the organization-wide one after) gets only the ids that also hold on every
// scoped project: Studio looks an id up on the project and on the organization and takes either, so
// an organization id that a scoped role withdraws would still pass.
func fgaOrgIDs(a *members.Access, org members.OrgRef, m members.Membership) []string {
	ids := fgaIDs(a, org, "")
	if m.RoleID == 0 {
		return ids
	}
	for _, sr := range m.Scoped {
		for _, ref := range sr.Refs {
			here := map[string]bool{}
			for _, id := range fgaIDs(a, org, ref) {
				here[id] = true
			}
			keep := ids[:0:0]
			for _, id := range ids {
				if here[id] || !fgaProjectID(id) {
					keep = append(keep, id)
				}
			}
			ids = keep
		}
	}
	return ids
}

// fgaProjectID reports whether the id is listed for some project route, so that a project entry
// can speak for it.
func fgaProjectID(id string) bool {
	return fgaProjectIDs[id]
}

var fgaProjectIDs = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range fgaKeys {
		if k.project {
			for _, g := range k.groups {
				for _, id := range g {
					m[id] = true
				}
			}
		}
	}
	return m
}()
