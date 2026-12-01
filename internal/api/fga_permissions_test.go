package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/api/fga"
	"github.com/supavise/supavise/internal/members"
)

type fgaOrgEntry struct {
	Slug        string   `json:"slug"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
	Projects    []struct {
		Ref         string   `json:"ref"`
		Role        string   `json:"role"`
		Permissions []string `json:"permissions"`
	} `json:"projects"`
}

func fgaResponse(t *testing.T, rf *rolesFixture, role string) fgaOrgEntry {
	t.Helper()
	rec := rf.status(200, role, "GET", "/platform/profile/permissions/v2", nil)
	validateAgainstSpec(t, "GET /platform/profile/permissions/v2", rec.Body.Bytes())
	var out struct {
		Organizations []fgaOrgEntry `json:"organizations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if role == "stranger" {
		if len(out.Organizations) != 0 {
			t.Fatalf("a user without a membership has organizations: %s", rec.Body)
		}
		return fgaOrgEntry{}
	}
	if len(out.Organizations) != 1 {
		t.Fatalf("%s: %s", role, rec.Body)
	}
	return out.Organizations[0]
}

// studioHolds is doPermissionsCheckV2 of apps/studio/hooks/misc/useCheckPermissionsV2.ts: every id
// of at least one group is on the project's entry or on the organization's.
func studioHolds(e fgaOrgEntry, groups [][]string, ref string) bool {
	has := func(list []string, id string) bool {
		for _, x := range list {
			if x == id {
				return true
			}
		}
		return false
	}
	var proj []string
	for _, p := range e.Projects {
		if ref != "" && p.Ref == ref {
			proj = p.Permissions
		}
	}
	for _, g := range groups {
		ok := len(g) > 0
		for _, id := range g {
			ok = ok && (has(proj, id) || has(e.Permissions, id))
		}
		if ok {
			return true
		}
	}
	return false
}

// scopedTokenIDs are the permission ids of hosted's API: the enum of CreateScopedAccessTokenBody in
// the pinned platform spec, which is every id Studio can ask about.
func scopedTokenIDs(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("gen/specs/platform.json")
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Items struct {
						Enum []string `json:"enum"`
					} `json:"items"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	ids := d.Components.Schemas["CreateScopedAccessTokenBody"].Properties["permissions"].Items.Enum
	if len(ids) < 100 {
		t.Fatalf("%d ids in the enum of the scoped token permissions", len(ids))
	}
	return ids
}

func idSet(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func fgaAccess(t *testing.T, rf *rolesFixture, role string) (*members.Access, members.OrgRef) {
	t.Helper()
	a, err := rf.srv.members.Access(t.Context(), rf.ids[role])
	if err != nil {
		t.Fatal(err)
	}
	return a, members.OrgRef{ID: rf.org.ID, Slug: rf.org.Slug}
}

// The Owner holds every id of hosted's permission vocabulary, the ones Studio's requirement file
// names and the ones it checks by name.
func TestFGAOwnerHoldsEveryId(t *testing.T) {
	rf := newRolesFixture(t)
	e := fgaResponse(t, rf, "owner")
	have := idSet(e.Permissions)
	enum := scopedTokenIDs(t)
	for _, id := range enum {
		if !have[id] {
			t.Errorf("the Owner lacks %s", id)
		}
	}
	for _, id := range fga.Load().IDs() {
		if !have[id] {
			t.Errorf("the Owner lacks %s, which fga-requirements.ts names", id)
		}
	}
	if len(e.Projects) != 0 {
		t.Errorf("an organization-wide role lists no project: %v", e.Projects)
	}
	if e.Role != "owner" || e.Slug != "default" {
		t.Errorf("entry %+v", e)
	}
}

// Every id Studio can ask about has a route whose rule decides it, and the ids of the requirement
// file are all known to hosted's API: a new id in a re-pinned Studio fails here until a rule
// covers it.
func TestFGAEveryIdHasARule(t *testing.T) {
	known := idSet(scopedTokenIDs(t))
	ruled := map[string]bool{}
	for _, k := range fgaKeys {
		for _, g := range k.groups {
			for _, id := range g {
				ruled[id] = true
			}
		}
	}
	for id := range known {
		if !ruled[id] {
			t.Errorf("%s is a permission of hosted's API and no route decides it: add a fgaRepresentatives entry", id)
		}
	}
	for _, id := range fga.Load().IDs() {
		if !known[id] {
			t.Errorf("%s is in fga-requirements.ts and not in the scoped-token enum of the spec", id)
		}
	}
	for id := range fgaServerRules {
		if !known[id] {
			t.Errorf("fgaServerRules names %s, which is not a permission", id)
		}
	}
	for _, r := range fgaRepresentatives {
		if !known[r.id] {
			t.Errorf("fgaRepresentatives names %s, which is not a permission", r.id)
		}
	}
	for key := range fgaStricterKeys {
		if _, ok := fga.Load().Requirements[key]; !ok {
			t.Errorf("fgaStricterKeys names %s, which is not a key of fga-requirements.ts", key)
		}
	}
}

// A Read-only member holds no id that writes, creates or deletes, but the ones for saved content
// (SQL snippets and notebooks), which hosted lets every role create and change when they are its own.
func TestFGAReadOnlyHoldsNoWriteIds(t *testing.T) {
	rf := newRolesFixture(t)
	for _, role := range []string{"ro"} {
		e := fgaResponse(t, rf, role)
		if e.Role != "readonly" {
			t.Fatalf("role %q", e.Role)
		}
		for _, id := range e.Permissions {
			if strings.HasSuffix(id, "_write") || strings.HasSuffix(id, "_create") || strings.HasSuffix(id, "_delete") {
				if id == "project_snippets_write" || id == "project_notebooks_write" {
					continue
				}
				t.Errorf("a Read-only member holds %s", id)
			}
		}
		have := idSet(e.Permissions)
		for _, id := range []string{"database_read", "storage_read", "edge_functions_read", "auth_config_read", "organization_admin_read"} {
			if !have[id] {
				t.Errorf("a Read-only member lacks %s", id)
			}
		}
		for _, id := range []string{"api_gateway_keys_secret_read"} {
			if have[id] {
				t.Errorf("a Read-only member holds %s: the service key is not theirs to read", id)
			}
		}
	}
}

// What a Developer and an Administrator hold follows the rules of their roles: content, not
// settings, for the first; everything but the Owner's for the second.
func TestFGADeveloperAndAdministrator(t *testing.T) {
	rf := newRolesFixture(t)
	dev := idSet(fgaResponse(t, rf, "dev").Permissions)
	for _, id := range []string{"database_read", "database_write", "storage_write", "edge_functions_write", "auth_users_write",
		"branching_development_create", "project_snippets_write", "api_gateway_keys_secret_read", "project_operations_write"} {
		if !dev[id] {
			t.Errorf("a Developer lacks %s", id)
		}
	}
	for _, id := range []string{"project_admin_write", "auth_config_write", "api_gateway_keys_write", "members_write", "billing_write",
		"organization_admin_write", "database_config_write", "edge_functions_secrets_write", "backups_write",
		"branching_production_create", "branching_production_write", "branching_production_delete", "organization_projects_create"} {
		if dev[id] {
			t.Errorf("a Developer holds %s", id)
		}
	}
	admin := idSet(fgaResponse(t, rf, "admin").Permissions)
	for _, id := range []string{"project_admin_write", "auth_config_write", "members_write", "billing_write", "organization_admin_write",
		"branching_production_create", "database_write", "organization_projects_create"} {
		if !admin[id] {
			t.Errorf("an Administrator lacks %s", id)
		}
	}
}

// A member whose role is scoped to one project holds ids on that project only; on any other
// project and on the organization they hold what the organization lets every member see.
func TestFGAProjectScopedMemberHoldsIdsForThatProjectOnly(t *testing.T) {
	rf := newRolesFixture(t)
	e := fgaResponse(t, rf, "scoped")
	if e.Role != "member" || len(e.Projects) != 1 || e.Projects[0].Ref != testRef || e.Projects[0].Role != "developer" {
		t.Fatalf("entry %+v", e)
	}
	org, proj := idSet(e.Permissions), idSet(e.Projects[0].Permissions)
	for _, id := range []string{"database_write", "storage_write", "edge_functions_write", "database_read"} {
		if !proj[id] {
			t.Errorf("the project entry lacks %s", id)
		}
		if org[id] {
			t.Errorf("the organization entry holds %s: it would apply to every project", id)
		}
	}
	for id := range org {
		if fgaProjectID(id) && !strings.HasSuffix(id, "_read") && id != "snippets_read" {
			t.Errorf("the organization entry holds the project id %s", id)
		}
	}
	for _, c := range []struct {
		key string
		ref string
		may bool
	}{
		{"POST /platform/pg-meta/{ref}/query", testRef, true},
		{"POST /platform/pg-meta/{ref}/query", secondRef, false},
		{"PUT /v1/projects/{ref}/functions", testRef, true},
		{"PUT /v1/projects/{ref}/functions", secondRef, false},
		{"PATCH /v1/projects/{ref}", testRef, false},
	} {
		groups := fga.Load().Requirements[c.key]
		if groups == nil {
			t.Fatalf("%s is not a key of the requirements", c.key)
		}
		if got := studioHolds(e, groups, c.ref); got != c.may {
			t.Errorf("%s on %s: Studio's check says %v, want %v", c.key, c.ref, got, c.may)
		}
	}
}

// What Studio's check passes, the server's rule for the same route allows, for every role, on the
// organization and on each project, except the routes that fgaStricterKeys lists with their reason.
// This is the property the whole derivation exists for: the dashboard offers nothing the server
// refuses.
func TestFGAIdsAreNeverMoreThanTheServerAllows(t *testing.T) {
	rf := newRolesFixture(t)
	for _, role := range []string{"owner", "admin", "dev", "ro", "scoped"} {
		e := fgaResponse(t, rf, role)
		a, org := fgaAccess(t, rf, role)
		for _, ref := range []string{"", testRef, secondRef} {
			for _, k := range fgaKeys {
				if !k.project && ref != "" {
					continue
				}
				if _, stricter := fgaStricterKeys[k.method+" "+k.path]; stricter {
					continue
				}
				if studioHolds(e, k.groups, ref) && !k.allows(a, org, ref) {
					t.Errorf("%s on %q: Studio's check passes for %s %s %v and the server's rule refuses it", role, ref, k.method, k.path, k.groups)
				}
			}
		}
	}
}

// Where a handler checks more than its route, the id follows the handler: a Developer may create a
// schema-only branch and may not copy production, which the production ids stand for.
func TestFGAServerRulesNarrowTheirIds(t *testing.T) {
	rf := newRolesFixture(t)
	for role, want := range map[string]map[string]bool{
		"owner": {"branching_production_create": true, "database_write": true, "api_gateway_keys_secret_read": true},
		"admin": {"branching_production_create": true, "database_write": true, "api_gateway_keys_secret_read": true},
		"dev":   {"branching_production_create": false, "branching_development_create": true, "database_write": true, "api_gateway_keys_secret_read": true},
		"ro":    {"branching_production_create": false, "database_write": false, "database_read": true, "api_gateway_keys_secret_read": false},
	} {
		have := idSet(fgaResponse(t, rf, role).Permissions)
		for id, w := range want {
			if have[id] != w {
				t.Errorf("%s: %s = %v, want %v", role, id, have[id], w)
			}
		}
	}
}

// A member who holds an organization-wide role and a scoped one (Studio assigns the scoped role
// first) is not given an organization id that the scoped role withdraws.
func TestFGAMixedRolesDoNotOverGrant(t *testing.T) {
	rf := newRolesFixture(t)
	_, org := fgaAccess(t, rf, "owner")
	a := &members.Access{UserID: "u", Memberships: []members.Membership{{
		OrgID: org.ID, RoleID: members.RoleDeveloper,
		Scoped: []members.ProjectRole{{OrgID: org.ID, UserID: "u", BaseRoleID: members.RoleReadOnly, Refs: []string{testRef}}},
	}}}
	m := a.Membership(org.ID)
	orgIDs, projIDs := idSet(fgaOrgIDs(a, org, m)), idSet(fgaIDs(a, org, testRef))
	// The scoped Read-only role's restriction on the service key takes over on that project, although
	// the organization-wide Developer role reads it.
	if projIDs["api_gateway_keys_secret_read"] {
		t.Fatal("the scoped Read-only role does not read the service key on its project")
	}
	if idSet(fgaIDs(a, org, ""))["api_gateway_keys_secret_read"] == false {
		t.Fatal("the organization-wide Developer role reads the service key")
	}
	if orgIDs["api_gateway_keys_secret_read"] {
		t.Error("the organization entry holds api_gateway_keys_secret_read that the scoped role withdraws on the project")
	}
	if !orgIDs["database_write"] || !orgIDs["billing_read"] {
		t.Errorf("the organization-wide role's other ids stay: %v", orgIDs)
	}
}

// The legacy list stays for the checks Studio still makes by action.
func TestLegacyPermissionsListIsKept(t *testing.T) {
	rf := newRolesFixture(t)
	rec := rf.status(200, "dev", "GET", "/platform/profile/permissions", nil)
	if !strings.Contains(rec.Body.String(), `"actions"`) {
		t.Errorf("%s", rec.Body)
	}
}
