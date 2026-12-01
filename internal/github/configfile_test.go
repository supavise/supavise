package github

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPickConfigFileFollowsTheCLI(t *testing.T) {
	has := func(names ...string) func(string) bool {
		return func(n string) bool {
			for _, m := range names {
				if m == n {
					return true
				}
			}
			return false
		}
	}
	for _, c := range []struct {
		have []string
		want string
		err  bool
	}{
		{nil, "", false},
		{[]string{"config.toml"}, "config.toml", false},
		{[]string{"config.jsonc"}, "config.jsonc", false},
		{[]string{"config.json"}, "config.json", false},
		{[]string{"config.toml", "config.jsonc"}, "config.jsonc", false},
		{[]string{"config.toml", "config.json"}, "config.json", false},
		{[]string{"config.json", "config.jsonc"}, "", true},
		{[]string{"config.json", "config.jsonc", "config.toml"}, "", true},
	} {
		got, err := pickConfigFile(has(c.have...))
		if got != c.want || (err != nil) != c.err {
			t.Errorf("pickConfigFile(%v) = %q, %v; want %q, error %v", c.have, got, err, c.want, c.err)
		}
	}
}

// What `supabase init` of CLI 3.4 writes: a $schema key, line comments, a commented-out key and
// trailing commas. Strings keep their // and commas.
const initJSONC = `{
  "$schema": "https://supabase.com/schemas/config/v1.json",
  // A string used to distinguish projects.
  "project_id": "app",
  "api": {
    "enabled": true,
    "max_rows": 500, /* the default is 1000 */
    // "db_pool": 10,
    "schemas": ["public", "graphql_public",],
  },
  "auth": {
    "site_url": "https://example.test/a,b//c",
    "jwt_expiry": 3600,
    "smtp": {"port": 587},
  },
  "remotes": {"staging": {"project_id": "abcdefghijklmnopqrst", "auth": {"site_url": "https://staging.test"}}},
}
`

func TestParseConfigFileReadsJSONCLikeTOML(t *testing.T) {
	doc, err := ParseConfigFile("config.jsonc", []byte(initJSONC))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["$schema"]; ok {
		t.Fatalf("$schema is not a setting: %v", doc)
	}
	api := doc["api"].(map[string]any)
	if api["max_rows"] != int64(500) || api["enabled"] != true || len(api["schemas"].([]any)) != 2 || api["db_pool"] != nil {
		t.Fatalf("api = %v", api)
	}
	auth := doc["auth"].(map[string]any)
	if auth["site_url"] != "https://example.test/a,b//c" || auth["jwt_expiry"] != int64(3600) {
		t.Fatalf("auth = %v", auth)
	}

	// The same document as TOML makes the same plan.
	toml, err := ParseConfig([]byte(`project_id = "app"
[api]
enabled = true
max_rows = 500
schemas = ["public", "graphql_public"]
[auth]
site_url = "https://example.test/a,b//c"
jwt_expiry = 3600
[auth.smtp]
port = 587
[remotes.staging]
project_id = "abcdefghijklmnopqrst"
[remotes.staging.auth]
site_url = "https://staging.test"
`))
	if err != nil {
		t.Fatal(err)
	}
	pj, err := PlanConfig(PlanInput{Doc: doc, Ref: "abcdefghijklmnopqrst"})
	if err != nil {
		t.Fatal(err)
	}
	pt, err := PlanConfig(PlanInput{Doc: toml, Ref: "abcdefghijklmnopqrst"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pj.Patches) == 0 || len(pj.Patches) != len(pt.Patches) {
		t.Fatalf("JSONC plan %v, TOML plan %v", pj.Patches, pt.Patches)
	}
	for svc, patch := range pt.Patches {
		for k, v := range patch {
			if got := pj.Patches[svc][k]; got != v {
				t.Errorf("%s %s: JSONC gives %v (%T), TOML %v (%T)", svc, k, got, got, v, v)
			}
		}
	}
}

func TestParseConfigFileRefusesWhatIsNotAnObject(t *testing.T) {
	for _, b := range []string{``, `[]`, `{"a": 1} {"b": 2}`, `{"a": }`, `{"a": 1`, "null"} {
		if _, err := ParseConfigFile("config.json", []byte(b)); err == nil {
			t.Errorf("%q parsed", b)
		}
	}
	if _, err := ParseConfigFile("config.json", []byte("\xef\xbb\xbf{\"project_id\": \"x\"}")); err != nil {
		t.Errorf("a byte order mark: %v", err)
	}
}

func TestConnectionConfigPrefersJSONOverTOML(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.gh.setCommit("both", map[string]string{
		"supabase/config.toml":  "project_id = \"from-toml\"\n",
		"supabase/config.jsonc": "{\n  // the CLI reads this one\n  \"project_id\": \"from-jsonc\",\n}\n",
	})
	doc, err := h.svc.ConnectionConfig(ctx, &h.conn, "both")
	if err != nil || doc.Path != "supabase/config.jsonc" || doc.Config["project_id"] != "from-jsonc" || doc.SHA == "" || *doc.Ref != "both" {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	h.gh.setCommit("jsononly", map[string]string{"supabase/config.json": `{"project_id": "from-json"}`})
	if doc, err = h.svc.ConnectionConfig(ctx, &h.conn, "jsononly"); err != nil || doc.Path != "supabase/config.json" || doc.Config["project_id"] != "from-json" {
		t.Fatalf("config.json: %+v, %v", doc, err)
	}
	h.gh.setCommit("twojson", map[string]string{"supabase/config.json": `{}`, "supabase/config.jsonc": `{}`})
	if _, err = h.svc.ConnectionConfig(ctx, &h.conn, "twojson"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "both exist") {
		t.Fatalf("config.json and config.jsonc together: %v", err)
	}
	h.gh.setCommit("broken", map[string]string{"supabase/config.jsonc": `{"a": `})
	if _, err = h.svc.ConnectionConfig(ctx, &h.conn, "broken"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("broken JSONC: %v", err)
	}
}

func TestAPullRequestWithConfigJSONCConfiguresTheBranch(t *testing.T) {
	h := newHarness(t)
	h.gh.setCommit("sha-j", repoFiles(map[string]string{
		"supabase/config.toml":  "project_id = \"app\"\n[api]\nmax_rows = 111\n",
		"supabase/config.jsonc": "{\n  \"project_id\": \"app\",\n  // the CLI reads this file\n  \"api\": {\"max_rows\": 222,},\n}\n",
	}))
	if res := h.deliver("pull_request", "dj", h.prEvent("opened", 13, "feature/jsonc", "sha-j")); res.Status != 202 {
		t.Fatalf("%+v", res)
	}
	b := h.br.byName("feature/jsonc")
	if b == nil {
		t.Fatal("no branch")
	}
	if got := h.host.patches["postgrest@"+b.Ref]["max_rows"]; got != int64(222) {
		t.Fatalf("config.jsonc max_rows reached the branch as %v (config.toml says 111)", got)
	}
}
