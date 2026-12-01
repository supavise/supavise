package api

import (
	"encoding/json"
	"testing"
)

func fnList(t *testing.T, f *fixture) map[string]map[string]any {
	t.Helper()
	rec := f.do("GET", "/v1/projects/"+testRef+"/functions", nil)
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	out := map[string]map[string]any{}
	for _, m := range list {
		out[m["slug"].(string)] = m
	}
	return out
}

// The Supabase CLI sends PUT /v1/projects/{ref}/functions after it deployed two or more functions.
func TestBulkUpdateFunctions(t *testing.T) {
	f := newFixture(t)
	h := &recordingHook{}
	withHook(t, f, h)
	base := "/v1/projects/" + testRef
	for _, slug := range []string{"one", "two"} {
		if rec := f.do("POST", base+"/functions?slug="+slug+"&entrypoint_path=file:///x/index.ts", bundleBody("eszip "+slug), "Content-Type", EszipMediaType); rec.Code != 201 {
			t.Fatalf("deploy %s: %d %s", slug, rec.Code, rec.Body)
		}
	}
	before := fnList(t, f)
	calls := h.count()

	body := []map[string]any{
		{"id": "x", "slug": "one", "name": "First", "status": "ACTIVE", "version": 9, "verify_jwt": false},
		{"id": "y", "slug": "two", "name": "two", "status": "ACTIVE", "version": 1, "entrypoint_path": before["two"]["entrypoint_path"]},
		{"id": "z", "slug": "three", "name": "Third", "status": "ACTIVE", "version": 1, "verify_jwt": true},
	}
	rec := f.do("PUT", base+"/functions", body)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	validateAgainstSpec(t, "PUT /v1/projects/{ref}/functions", rec.Body.Bytes())
	var resp struct {
		Functions []map[string]any `json:"functions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Functions) != 3 {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	after := fnList(t, f)
	if after["one"]["name"] != "First" || after["one"]["verify_jwt"] != false {
		t.Errorf("one: %v", after["one"])
	}
	// The body's version (9, 1) is not taken: a deploy has bumped it already. A function the body
	// leaves as it is keeps its version.
	if after["two"]["version"] != before["two"]["version"] {
		t.Errorf("two: version %v, was %v", after["two"]["version"], before["two"]["version"])
	}
	if v, _ := after["one"]["version"].(float64); v == 9 {
		t.Errorf("one took the body's version")
	}
	if after["three"]["name"] != "Third" {
		t.Errorf("a slug that was not deployed is created: %v", after["three"])
	}
	if h.count() != calls+1 {
		t.Errorf("the runtime heard %d times, want once for the whole call", h.count()-calls)
	}
	// Idempotent: a second call changes nothing, versions included, and does not tell the runtime.
	if rec := f.do("PUT", base+"/functions", body); rec.Code != 200 {
		t.Fatalf("again: %d %s", rec.Code, rec.Body)
	}
	again := fnList(t, f)
	for slug := range after {
		if again[slug]["version"] != after[slug]["version"] {
			t.Errorf("%s: version %v after a second call, was %v", slug, again[slug]["version"], after[slug]["version"])
		}
	}
	if h.count() != calls+1 {
		t.Errorf("a call that changed nothing told the runtime")
	}
	// The body is checked whole before anything changes.
	for name, bad := range map[string][]map[string]any{
		"a bad slug":  {{"slug": "ok", "name": "Changed"}, {"slug": "9bad"}},
		"a duplicate": {{"slug": "one", "name": "x"}, {"slug": "one", "name": "y"}},
		"no slug":     {{"name": "x"}},
	} {
		if rec := f.do("PUT", base+"/functions", bad); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if got := fnList(t, f); got["ok"] != nil || got["one"]["name"] != "First" {
		t.Errorf("a refused body changed something: %v", got)
	}
	if rec := f.do("PUT", "/v1/projects/zzzzzzzzzzzzzzzzzzzz/functions", body); rec.Code != 404 {
		t.Errorf("unknown project: %d", rec.Code)
	}
}

func TestDeleteAllFunctions(t *testing.T) {
	f := newFixture(t)
	h := &recordingHook{}
	withHook(t, f, h)
	base := "/v1/projects/" + testRef
	for _, slug := range []string{"one", "two"} {
		if rec := f.do("POST", base+"/functions?slug="+slug+"&entrypoint_path=file:///x/index.ts", bundleBody("eszip "+slug), "Content-Type", EszipMediaType); rec.Code != 201 {
			t.Fatalf("deploy %s: %d", slug, rec.Code)
		}
	}
	calls := h.count()
	for i, path := range []string{base + "/functions", "/v2/projects/" + testRef + "/functions"} {
		if rec := f.do("DELETE", path, nil); rec.Code != 204 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if i == 0 {
			if got := fnList(t, f); len(got) != 0 {
				t.Errorf("functions left: %v", got)
			}
			if h.count() != calls+1 {
				t.Errorf("the runtime heard %d times, want once", h.count()-calls)
			}
		}
	}
	if h.count() != calls+1 {
		t.Error("deleting nothing told the runtime")
	}
}
