package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/oauth"
)

// grantApp publishes an app, lets the signed-in user of f authorize it in the default organization
// and redeems the code, through the real Service, so that the app holds a live grant. It returns
// the id of the app.
func grantApp(t *testing.T, f *fixture, name, scope string) string {
	t.Helper()
	svc, ok := f.srv.oauth.(*oauth.Service)
	if !ok {
		t.Fatalf("Server.oauth is %T", f.srv.oauth)
	}
	svc.Admit = func(context.Context, string, int64) error { return nil }
	ctx := context.Background()
	redirect := "https://" + strings.ToLower(strings.ReplaceAll(name, " ", "-")) + ".example.test/cb"
	rec := f.do("POST", oauthAppsBase, map[string]any{
		"name": name, "website": "https://ci.example.test",
		"scopes": []string{"projects:read", "database:read"}, "redirect_uris": []string{redirect},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	created := oauthAppsObject(t, rec)
	appID, _ := created["id"].(string)
	secret, _ := created["client_secret"].(string)
	res, err := svc.StartAuthorization(ctx, oauth.AuthorizeRequest{ClientID: appID, ResponseType: oauth.ResponseTypeCode, RedirectURI: redirect, Scope: scope, State: "s"})
	if err != nil {
		t.Fatalf("StartAuthorization: %v", err)
	}
	approved, err := svc.Approve(ctx, oauth.ApproveRequest{AuthID: res.AuthID, UserID: f.userID, OrgID: f.org.ID, OrgSlug: f.org.Slug})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	u, err := url.Parse(approved.RedirectURL)
	if err != nil || u.Query().Get("code") == "" {
		t.Fatalf("approve gave %q", approved.RedirectURL)
	}
	if _, err := svc.Exchange(ctx, oauth.TokenRequest{GrantType: oauth.GrantTypeAuthorizationCode, ClientID: appID, ClientSecret: secret, Code: u.Query().Get("code"), RedirectURI: redirect}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	return appID
}

// pendingFor starts another authorization of the app, which the consent page would describe.
func pendingFor(t *testing.T, f *fixture, appID, redirect string) string {
	t.Helper()
	res, err := f.srv.oauth.(*oauth.Service).StartAuthorization(context.Background(), oauth.AuthorizeRequest{
		ClientID: appID, ResponseType: oauth.ResponseTypeCode, RedirectURI: redirect, Scope: "projects:read", State: "s"})
	if err != nil {
		t.Fatalf("StartAuthorization: %v", err)
	}
	return res.AuthID
}

type jsonAPIList struct {
	Data  []map[string]any `json:"data"`
	Links map[string]any   `json:"links"`
}

func listOf(t *testing.T, f *fixture, path string, key string) jsonAPIList {
	t.Helper()
	rec := f.do("GET", path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	validateAgainstSpec(t, key, rec.Body.Bytes())
	var out jsonAPIList
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOAuthApprovalsAndProfileGrants(t *testing.T) {
	f := newFixture(t)
	appID := grantApp(t, f, "Deploy bot", "projects:read")
	pending := pendingFor(t, f, appID, "https://deploy-bot.example.test/cb")
	org := "/platform/organizations/default/oauth/approvals"

	ap := listOf(t, f, org, "GET /platform/organizations/{slug}/oauth/approvals")
	if len(ap.Data) != 1 || ap.Data[0]["id"] != appID || ap.Data[0]["type"] != "oauth_app" {
		t.Fatalf("approvals %v", ap.Data)
	}
	attrs := ap.Data[0]["attributes"].(map[string]any)
	og := attrs["org_grant"].(map[string]any)
	if attrs["target"] != "organization" || attrs["app"].(map[string]any)["name"] != "Deploy bot" || len(og["approved_scopes"].([]any)) != 1 {
		t.Errorf("attributes %v", attrs)
	}
	if attrs["app"].(map[string]any)["created_by"] != "Default" {
		t.Errorf("a published app's author is its organization: %v", attrs["app"])
	}

	gr := listOf(t, f, org+"/"+appID+"/grants", "GET /platform/organizations/{slug}/oauth/approvals/{app_id}/grants")
	if len(gr.Data) != 1 || gr.Data[0]["id"] != og["grant_id"] {
		t.Fatalf("grants %v, the approval names %v", gr.Data, og["grant_id"])
	}
	ga := gr.Data[0]["attributes"].(map[string]any)
	if ga["kind"] != "organization_bound" || ga["user"] != nil || ga["projects"] != nil {
		t.Errorf("grant attributes %v", ga)
	}

	pf := f.do("GET", "/platform/organizations/default/oauth/authorizations/"+pending+"/preflight", nil)
	if pf.Code != http.StatusOK {
		t.Fatalf("preflight %d %s", pf.Code, pf.Body)
	}
	validateAgainstSpec(t, "GET /platform/organizations/{slug}/oauth/authorizations/{id}/preflight", pf.Body.Bytes())
	var pfBody map[string]any
	_ = json.Unmarshal(pf.Body.Bytes(), &pfBody)
	if eg, _ := pfBody["existing_grant"].(map[string]any); eg == nil || eg["grant_id"] != og["grant_id"] || pfBody["validation_failure"] != nil {
		t.Errorf("preflight %v", pfBody)
	}
	if rec := f.do("GET", "/platform/organizations/default/oauth/authorizations/not-a-uuid/preflight", nil); rec.Code != http.StatusNotFound {
		t.Errorf("preflight of a bad id: %d", rec.Code)
	}

	mine := listOf(t, f, "/platform/profile/oauth/grants", "GET /platform/profile/oauth/grants")
	if len(mine.Data) != 1 || mine.Data[0]["id"] != og["grant_id"] {
		t.Fatalf("profile grants %v", mine.Data)
	}
	pa := mine.Data[0]["attributes"].(map[string]any)
	if pa["organization"].(map[string]any)["slug"] != "default" || pa["app"].(map[string]any)["id"] != appID {
		t.Errorf("profile grant %v", pa)
	}

	// The user ends their own grant; the approval is gone with it.
	gid := mine.Data[0]["id"].(string)
	for _, bad := range []string{"not-a-uuid", oauthGrantUUID(9999999), "ffffffff-ffff-4fff-8fff-ffffffffffff"} {
		if rec := f.do("DELETE", "/platform/profile/oauth/grants/"+bad, nil); rec.Code != http.StatusNotFound {
			t.Errorf("DELETE grant %s: %d", bad, rec.Code)
		}
	}
	if rec := f.do("DELETE", "/platform/profile/oauth/grants/"+gid, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete grant: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("DELETE", "/platform/profile/oauth/grants/"+gid, nil); rec.Code != http.StatusNotFound {
		t.Errorf("delete grant twice: %d", rec.Code)
	}
	if got := listOf(t, f, org, "GET /platform/organizations/{slug}/oauth/approvals"); len(got.Data) != 0 {
		t.Errorf("approvals after the grant ended: %v", got.Data)
	}

	// An Owner revokes an approval for everyone.
	appID2 := grantApp(t, f, "Second", "projects:read")
	if rec := f.do("DELETE", org+"/"+appID2, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete approval: %d %s", rec.Code, rec.Body)
	}
	if got := listOf(t, f, "/platform/profile/oauth/grants", "GET /platform/profile/oauth/grants"); len(got.Data) != 0 {
		t.Errorf("grants after the approval was revoked: %v", got.Data)
	}
	if rec := f.do("DELETE", org+"/not-a-uuid", nil); rec.Code != http.StatusNotFound {
		t.Errorf("delete approval of a bad id: %d", rec.Code)
	}
	if rec := f.do("GET", "/platform/organizations/nope/oauth/approvals", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown organization: %d", rec.Code)
	}
}

func TestOAuthGrantUUIDRoundTrips(t *testing.T) {
	for _, id := range []int64{1, 42, 1 << 40} {
		got, ok := oauthGrantID(oauthGrantUUID(id))
		if !ok || got != id {
			t.Errorf("%d -> %q -> %d %v", id, oauthGrantUUID(id), got, ok)
		}
		if !uuidRe.MatchString(oauthGrantUUID(id)) {
			t.Errorf("%q is not a UUID", oauthGrantUUID(id))
		}
	}
	for _, bad := range []string{"", "x", "00000000-0000-0000-0000-000000000000", "00000000-0000-4000-8000-00000000000g", strings.Repeat("a", 36)} {
		if _, ok := oauthGrantID(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The consent page of a remote MCP client, end to end through the HTTP routes and the real
// OAuth service: the preflight before the first approval has no existing grant, the approval
// redirects with a code, the code redeems, and the next authorization's preflight, the
// organization's approvals and the user's grants all show the app.
func TestOAuthConsentFlowEndToEnd(t *testing.T) {
	f := newFixture(t)
	svc := f.srv.oauth.(*oauth.Service)
	svc.Admit = func(context.Context, string, int64) error { return nil }
	redirect := "https://mcp-client.example.test/cb"
	rec := f.do("POST", oauthAppsBase, map[string]any{"name": "MCP client", "website": "https://ci.example.test",
		"scopes": []string{"projects:read", "database:read"}, "redirect_uris": []string{redirect}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	created := oauthAppsObject(t, rec)
	appID, secret := created["id"].(string), created["client_secret"].(string)
	org := "/platform/organizations/default/oauth"
	preflight := func(id string) map[string]any {
		t.Helper()
		pf := f.do("GET", org+"/authorizations/"+id+"/preflight", nil)
		if pf.Code != http.StatusOK {
			t.Fatalf("preflight: %d %s", pf.Code, pf.Body)
		}
		validateAgainstSpec(t, "GET /platform/organizations/{slug}/oauth/authorizations/{id}/preflight", pf.Body.Bytes())
		var m map[string]any
		_ = json.Unmarshal(pf.Body.Bytes(), &m)
		return m
	}

	first := pendingFor(t, f, appID, redirect)
	if d := f.do("GET", "/platform/oauth/authorizations/"+first, nil); d.Code != http.StatusOK || jsonField(t, d, "app_id") != appID {
		t.Fatalf("describe: %d %s", d.Code, d.Body)
	}
	if m := preflight(first); m["existing_grant"] != nil || m["validation_failure"] != nil {
		t.Fatalf("preflight before the first approval: %v", m)
	}
	if got := listOf(t, f, org+"/approvals", "GET /platform/organizations/{slug}/oauth/approvals"); len(got.Data) != 0 {
		t.Fatalf("approvals before the approval: %v", got.Data)
	}
	ap := f.do("POST", org+"/authorizations/"+first, map[string]any{})
	if ap.Code != http.StatusCreated {
		t.Fatalf("approve: %d %s", ap.Code, ap.Body)
	}
	u, err := url.Parse(jsonField(t, ap, "url").(string))
	if err != nil || u.Query().Get("code") == "" || !strings.HasPrefix(u.String(), redirect) {
		t.Fatalf("approve url %v: %v", u, err)
	}
	if _, err := svc.Exchange(context.Background(), oauth.TokenRequest{GrantType: oauth.GrantTypeAuthorizationCode, ClientID: appID, ClientSecret: secret, Code: u.Query().Get("code"), RedirectURI: redirect}); err != nil {
		t.Fatalf("exchange: %v", err)
	}

	// A new authorization of the app finds the grant.
	second := pendingFor(t, f, appID, redirect)
	m := preflight(second)
	eg, _ := m["existing_grant"].(map[string]any)
	if eg == nil || eg["project_refs"] != nil {
		t.Fatalf("preflight after the approval: %v", m)
	}
	approvals := listOf(t, f, org+"/approvals", "GET /platform/organizations/{slug}/oauth/approvals")
	if len(approvals.Data) != 1 || approvals.Data[0]["id"] != appID {
		t.Fatalf("approvals: %v", approvals.Data)
	}
	if mine := listOf(t, f, "/platform/profile/oauth/grants", "GET /platform/profile/oauth/grants"); len(mine.Data) != 1 || mine.Data[0]["id"] != eg["grant_id"] {
		t.Fatalf("profile grants: %v", mine.Data)
	}
}
