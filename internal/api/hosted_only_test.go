package api

import (
	"strings"
	"testing"
)

func TestPlatformWebhooksAreRefusedHonestly(t *testing.T) {
	f := newFixture(t)
	for _, scope := range []string{"/v2/projects/" + testRef, "/v2/organizations/default"} {
		w := scope + "/webhooks"
		// Nothing is registered, so the lists are empty and say there is no next page.
		for _, p := range []string{w + "/endpoints", w + "/endpoints/0190a000-0000-7000-8000-000000000000/deliveries"} {
			rec := f.do("GET", p, nil)
			if rec.Code != 200 {
				t.Fatalf("GET %s: %d %s", p, rec.Code, rec.Body)
			}
			key := "GET /v2/projects/{ref}/webhooks/endpoints"
			if strings.Contains(scope, "organizations") {
				key = "GET /v2/organizations/{slug}/webhooks/endpoints"
			}
			if strings.HasSuffix(p, "/deliveries") {
				key += "/{id}/deliveries"
			}
			validateAgainstSpec(t, key, rec.Body.Bytes())
			if !strings.Contains(rec.Body.String(), `"data":[]`) {
				t.Errorf("%s: %s", p, rec.Body)
			}
		}
		id := "0190a000-0000-7000-8000-000000000000"
		for _, c := range []struct {
			method, path string
			want         int
		}{
			{"GET", w + "/endpoints/" + id, 404},
			{"DELETE", w + "/endpoints/" + id, 404},
			{"GET", w + "/deliveries/" + id, 404},
			{"POST", w + "/endpoints", 400},
			{"PATCH", w + "/endpoints/" + id, 400},
			{"POST", w + "/endpoints/" + id + "/test", 400},
			{"POST", w + "/deliveries/" + id + "/retry", 400},
		} {
			rec := f.do(c.method, c.path, map[string]any{})
			if rec.Code != c.want {
				t.Errorf("%s %s: %d %s, want %d", c.method, c.path, rec.Code, rec.Body, c.want)
			}
		}
		if rec := f.do("POST", w+"/endpoints", map[string]any{}); !strings.Contains(rec.Body.String(), "does not deliver platform webhooks") {
			t.Errorf("the reason: %s", rec.Body)
		}
	}
	for _, p := range []string{"/v2/projects/zzzzzzzzzzzzzzzzzzzz/webhooks/endpoints", "/v2/organizations/nope/webhooks/endpoints"} {
		if rec := f.do("GET", p, nil); rec.Code != 404 {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
}

func TestStorageJwksAndLifecycleAreAnsweredWhatIsTrue(t *testing.T) {
	f := newFixture(t)
	st := "/platform/storage/" + testRef
	rec := f.do("GET", st+"/jwks", nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	validateAgainstSpec(t, "GET /platform/storage/{ref}/jwks", rec.Body.Bytes())
	for _, c := range []struct{ method, path string }{
		{"POST", st + "/jwks/url-signing/standby"},
		{"POST", st + "/jwks/url-signing/standby/abc/swap"},
		{"PUT", st + "/jwks/abc"},
		{"PUT", st + "/buckets/b/lifecycle"},
	} {
		rec := f.do(c.method, c.path, map[string]any{})
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Supavise") {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	rec = f.do("GET", st+"/buckets/b/lifecycle", nil)
	if rec.Code != 200 {
		t.Fatalf("lifecycle: %d %s", rec.Code, rec.Body)
	}
	validateAgainstSpec(t, "GET /platform/storage/{ref}/buckets/{id}/lifecycle", rec.Body.Bytes())
	if rec := f.do("DELETE", st+"/buckets/b/lifecycle", nil); rec.Code != 200 {
		t.Errorf("delete lifecycle: %d", rec.Code)
	}
	for _, m := range []string{"GET", "DELETE"} {
		if rec := f.do(m, "/platform/storage/zzzzzzzzzzzzzzzzzzzz/buckets/b/lifecycle", nil); rec.Code != 404 {
			t.Errorf("%s of an unknown project: %d", m, rec.Code)
		}
	}
}

func TestNetworkRestrictionsReviewAndOnboardingSurvey(t *testing.T) {
	f := newFixture(t)
	rec := f.do("POST", "/v1/projects/"+testRef+"/network-restrictions/review", map[string]any{"decision": "apply"})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "no network restrictions") {
		t.Errorf("review: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("POST", "/v1/projects/zzzzzzzzzzzzzzzzzzzz/network-restrictions/review", map[string]any{}); rec.Code != 404 {
		t.Errorf("review of an unknown project: %d", rec.Code)
	}
	// Fire and forget, as on hosted: 204 whatever the body holds.
	for _, body := range []any{map[string]any{"organization_slug": "default", "role": "developer"}, nil} {
		if rec := f.do("POST", "/platform/organizations/onboarding-survey", body); rec.Code != 204 {
			t.Errorf("survey: %d %s", rec.Code, rec.Body)
		}
	}
}
