package api

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/members"
)

func nbLen(t *testing.T, rec *httptest.ResponseRecorder, path string) int {
	t.Helper()
	l, _ := jsonField(t, rec, path).([]any)
	return len(l)
}

func nbBody(attrs map[string]any) map[string]any {
	return map[string]any{"data": map[string]any{"type": "notebook", "attributes": attrs}}
}

var nbCells = []any{
	map[string]any{"type": "markdown", "text": "# Orders"},
	map[string]any{"type": "database", "sql": "select 1", "title": "One", "view": "chart", "chart": map[string]any{
		"type": "bar", "x_column": "a", "y_series": []any{map[string]any{"column": "b"}}, "scale": "linear", "cumulative": false, "show_labels": true}},
	map[string]any{"type": "log", "sql": "select 2", "time_range": map[string]any{"type": "relative", "unit": "hour", "amount": 3}},
}

func TestNotebooksCreateReadAndShareWithStudio(t *testing.T) {
	f := newFixture(t)
	base := "/v2/projects/" + testRef + "/notebooks"
	rec := f.do("POST", base, nbBody(map[string]any{"name": "Orders", "description": "d", "content": map[string]any{"cells": nbCells}}))
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	id := jsonField(t, rec, "data.id").(string)
	validateAgainstSpec(t, "POST /v2/projects/{ref}/notebooks", rec.Body.Bytes())
	for i, want := range []string{"markdown", "database", "log"} {
		if jsonField(t, rec, fmt.Sprintf("data.attributes.content.cells.%d.type", i)) != want || jsonField(t, rec, fmt.Sprintf("data.attributes.content.cells.%d.id", i)) == "" {
			t.Fatalf("cell %d: %s", i, rec.Body)
		}
	}
	if jsonField(t, rec, "data.attributes.content.cells.1.row_limit") != float64(100) || jsonField(t, rec, "data.attributes.url") != f.cfg.DashboardURL()+"/project/"+testRef+"/explorer/notebook/"+id {
		t.Fatalf("defaults: %s", rec.Body)
	}

	// Studio's content store holds the same notebook in Studio's shape.
	got := f.do("GET", "/platform/projects/"+testRef+"/content/item/"+id, nil)
	if got.Code != 200 || jsonField(t, got, "type") != "notebook" || jsonField(t, got, "visibility") != "project" ||
		jsonField(t, got, "content.cells.1._tag") != "database_cell" || jsonField(t, got, "content.cells.1.chart.y_series.0") != "b" ||
		jsonField(t, got, "content.cells.2.time_range._tag") != "relative_time_range" || jsonField(t, got, "content.schema_version") != float64(1) {
		t.Fatalf("studio item: %d %s", got.Code, got.Body)
	}
	if one := f.do("GET", base+"/"+id, nil); one.Code != 200 || jsonField(t, one, "data.attributes.name") != "Orders" {
		t.Fatalf("get: %d %s", one.Code, one.Body)
	} else {
		validateAgainstSpec(t, "GET /v2/projects/{ref}/notebooks/{id}", one.Body.Bytes())
	}
	if l := f.do("GET", base, nil); l.Code != 200 {
		t.Fatalf("list: %d", l.Code)
	} else {
		validateAgainstSpec(t, "GET /v2/projects/{ref}/notebooks", l.Body.Bytes())
	}

	// A save from Studio keeps the cell ids it echoes, assigns one to a new cell and shows in the API.
	cell0 := jsonField(t, rec, "data.attributes.content.cells.0.id").(string)
	put := f.do("PUT", "/platform/projects/"+testRef+"/content", map[string]any{"id": id, "name": "Orders v2", "type": "notebook", "visibility": "project",
		"content": map[string]any{"schema_version": 1, "cells": []any{
			map[string]any{"_tag": "markdown_cell", "_id": cell0, "text": "kept"},
			map[string]any{"_tag": "markdown_cell", "_id": "draft-x", "text": "new"},
		}}})
	if put.Code != 200 {
		t.Fatalf("studio put: %d %s", put.Code, put.Body)
	}
	one := f.do("GET", base+"/"+id, nil)
	if jsonField(t, one, "data.attributes.name") != "Orders v2" || jsonField(t, one, "data.attributes.content.cells.0.id") != cell0 ||
		jsonField(t, one, "data.attributes.content.cells.1.id") == "draft-x" || jsonField(t, one, "data.attributes.content.cells.1.text") != "new" {
		t.Fatalf("after studio put: %s", one.Body)
	}
	// A notebook Studio creates without cell ids gets them, and the API lists it.
	nid := "7a3b3d2a-8a51-4f6e-8c7e-0b2f4f6a1a11"
	f.do("PUT", "/platform/projects/"+testRef+"/content", map[string]any{"id": nid, "name": "From Studio", "type": "notebook", "visibility": "project",
		"content": map[string]any{"schema_version": 1, "cells": []any{map[string]any{"_tag": "database_cell", "sql": "select 1", "row_limit": 50}}}})
	if g := f.do("GET", base+"/"+nid, nil); g.Code != 200 || jsonField(t, g, "data.attributes.content.cells.0.id") == "" || jsonField(t, g, "data.attributes.content.cells.0.row_limit") != float64(50) {
		t.Fatalf("studio notebook: %d %s", g.Code, g.Body)
	}
	if bad := f.do("PUT", "/platform/projects/"+testRef+"/content", map[string]any{"name": "x", "type": "notebook", "content": map[string]any{"cells": "no"}}); bad.Code != 400 {
		t.Fatalf("malformed studio notebook: %d", bad.Code)
	}
}

func TestNotebooksUpdateDeleteAndErrors(t *testing.T) {
	f := newFixture(t)
	base := "/v2/projects/" + testRef + "/notebooks"
	rec := f.do("POST", base, nbBody(map[string]any{"name": "N", "content": map[string]any{"cells": nbCells}}))
	id := jsonField(t, rec, "data.id").(string)
	c0 := jsonField(t, rec, "data.attributes.content.cells.0.id").(string)

	// Attributes change and the body stays.
	if p := f.do("PATCH", base+"/"+id, nbBody(map[string]any{"name": "Renamed", "favorite": true})); p.Code != 200 ||
		jsonField(t, p, "data.attributes.favorite") != true || jsonField(t, p, "data.attributes.content.cells.2.type") != "log" {
		t.Fatalf("patch attributes: %d %s", p.Code, p.Body)
	}
	// Content replaces the body; an echoed id keeps its cell.
	p := f.do("PATCH", base+"/"+id, nbBody(map[string]any{"content": map[string]any{"cells": []any{
		map[string]any{"id": c0, "type": "markdown", "text": "edited"}, map[string]any{"type": "markdown", "text": "added"}}}}))
	if p.Code != 200 || jsonField(t, p, "data.attributes.content.cells.0.id") != c0 || jsonField(t, p, "data.attributes.content.cells.1.id") == "" || nbLen(t, p, "data.attributes.content.cells") != 2 {
		t.Fatalf("patch content: %d %s", p.Code, p.Body)
	}
	validateAgainstSpec(t, "PATCH /v2/projects/{ref}/notebooks/{id}", p.Body.Bytes())
	for name, c := range map[string]struct {
		attrs map[string]any
		code  string
	}{
		"unknown cell":   {map[string]any{"content": map[string]any{"cells": []any{map[string]any{"id": "nope", "type": "markdown", "text": "x"}}}}, "notebook_cell_unknown"},
		"repeated cell":  {map[string]any{"content": map[string]any{"cells": []any{map[string]any{"id": c0, "type": "markdown", "text": "x"}, map[string]any{"id": c0, "type": "markdown", "text": "y"}}}}, "notebook_cell_duplicate"},
		"bad cell type":  {map[string]any{"content": map[string]any{"cells": []any{map[string]any{"type": "chart"}}}}, "bad_request"},
		"empty name":     {map[string]any{"name": ""}, "bad_request"},
		"too many lines": {map[string]any{"content": map[string]any{"cells": []any{map[string]any{"type": "database", "sql": "x", "row_limit": 0}}}}, "bad_request"},
	} {
		r := f.do("PATCH", base+"/"+id, nbBody(c.attrs))
		if r.Code != 400 || jsonField(t, r, "error.code") != c.code {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
	}
	if r := f.do("POST", base, nbBody(map[string]any{"name": "D", "content": map[string]any{"cells": []any{
		map[string]any{"id": "a", "type": "markdown", "text": "x"}, map[string]any{"id": "a", "type": "markdown", "text": "y"}}}})); r.Code != 400 || jsonField(t, r, "error.code") != "notebook_cell_duplicate" {
		t.Errorf("create with repeated ids: %d %s", r.Code, r.Body)
	}
	if r := f.do("POST", base, nbBody(map[string]any{"content": map[string]any{"cells": []any{}}})); r.Code != 400 {
		t.Errorf("create without a name: %d", r.Code)
	}

	// A SQL snippet is not a notebook.
	snip := "5b3b3d2a-8a51-4f6e-8c7e-0b2f4f6a1a11"
	f.do("PUT", "/platform/projects/"+testRef+"/content", map[string]any{"id": snip, "name": "s", "type": "sql", "visibility": "project", "content": map[string]any{"sql": "select 1"}})
	for _, m := range []string{"GET", "PATCH", "DELETE"} {
		if r := f.do(m, base+"/"+snip, nbBody(map[string]any{"name": "x"})); r.Code != 404 || jsonField(t, r, "error.code") != "notebook_not_found" {
			t.Errorf("%s of a snippet: %d %s", m, r.Code, r.Body)
		}
	}
	if r := f.do("GET", base+"/not-a-uuid", nil); r.Code != 404 {
		t.Errorf("bad id: %d", r.Code)
	}
	if r := f.do("DELETE", base+"/"+id, nil); r.Code != 204 {
		t.Fatalf("delete: %d %s", r.Code, r.Body)
	}
	if r := f.do("GET", base+"/"+id, nil); r.Code != 404 {
		t.Fatalf("after delete: %d", r.Code)
	}
}

func TestNotebooksListPagesSortsAndFilters(t *testing.T) {
	f := newFixture(t)
	base := "/v2/projects/" + testRef + "/notebooks"
	for _, n := range []string{"b-two", "a-one", "c-three", "B-other-four", "e-five"} {
		if r := f.do("POST", base, nbBody(map[string]any{"name": n, "content": map[string]any{"cells": []any{}}})); r.Code != 201 {
			t.Fatalf("create %s: %d", n, r.Code)
		}
	}
	names := func(rec *httptest.ResponseRecorder) []string {
		var out []string
		for i := 0; i < nbLen(t, rec, "data"); i++ {
			out = append(out, jsonField(t, rec, fmt.Sprintf("data.%d.attributes.name", i)).(string))
		}
		return out
	}
	rec := f.do("GET", base+"?sort=name&page[size]=2", nil)
	if rec.Code != 200 || strings.Join(names(rec), ",") != "a-one,B-other-four" || jsonField(t, rec, "data.0.attributes.content") != nil {
		t.Fatalf("page 1: %d %s", rec.Code, rec.Body)
	}
	next := jsonField(t, rec, "links.next").(string)
	if !strings.HasPrefix(next, "/v2/projects/"+testRef+"/notebooks?") || !strings.Contains(next, "page[after]=") || !strings.Contains(next, "sort=name") || jsonField(t, rec, "links.prev") != nil {
		t.Fatalf("next link: %s", next)
	}
	rec = f.do("GET", next, nil)
	if strings.Join(names(rec), ",") != "b-two,c-three" || jsonField(t, rec, "links.prev") == nil {
		t.Fatalf("page 2: %s", rec.Body)
	}
	rec = f.do("GET", jsonField(t, rec, "links.next").(string), nil)
	if strings.Join(names(rec), ",") != "e-five" || jsonField(t, rec, "links.next") != nil {
		t.Fatalf("page 3: %s", rec.Body)
	}
	back := f.do("GET", jsonField(t, rec, "links.prev").(string), nil)
	if strings.Join(names(back), ",") != "b-two,c-three" {
		t.Fatalf("back: %s", back.Body)
	}
	if rec := f.do("GET", base+"?filter[name]=OTHER", nil); strings.Join(names(rec), ",") != "B-other-four" {
		t.Fatalf("filter: %s", rec.Body)
	}
	if rec := f.do("GET", base+"?sort=-name", nil); names(rec)[0] != "e-five" {
		t.Fatalf("sort -name: %s", rec.Body)
	}
	if rec := f.do("GET", base+"?sort=bogus", nil); rec.Code != 400 || jsonField(t, rec, "error.code") != "notebook_sort_invalid" {
		t.Fatalf("bad sort: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"page[size]=0", "page[size]=101", "page[size]=x", "page[after]=unknown"} {
		if rec := f.do("GET", base+"?"+q, nil); rec.Code != 400 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
}

func TestNotebooksBelongToTheirOwnerLikeSharedSnippets(t *testing.T) {
	f := newFixture(t)
	other := f.signJWT(map[string]any{"sub": "22222222-2222-4333-8444-555555555555", "email": "other@example.test", "role": "authenticated"})
	f.addMember("22222222-2222-4333-8444-555555555555", members.RoleDeveloper)
	base := "/v2/projects/" + testRef + "/notebooks"
	id := jsonField(t, f.do("POST", base, nbBody(map[string]any{"name": "Owner's", "content": map[string]any{"cells": []any{}}})), "data.id").(string)
	// A Developer reads it, and changes or deletes only their own.
	if r := f.doAs(other, "GET", base+"/"+id, nil); r.Code != 200 {
		t.Fatalf("read by a developer: %d", r.Code)
	}
	if r := f.doAs(other, "PATCH", base+"/"+id, nbBody(map[string]any{"name": "x"})); r.Code != 403 {
		t.Fatalf("patch by a developer: %d %s", r.Code, r.Body)
	}
	if r := f.doAs(other, "DELETE", base+"/"+id, nil); r.Code != 403 {
		t.Fatalf("delete by a developer: %d", r.Code)
	}
	mine := jsonField(t, f.doAs(other, "POST", base, nbBody(map[string]any{"name": "Mine", "content": map[string]any{"cells": []any{}}})), "data.id").(string)
	if r := f.doAs(other, "PATCH", base+"/"+mine, nbBody(map[string]any{"name": "Mine 2"})); r.Code != 200 || jsonField(t, r, "data.attributes.updated_by.id") == nil {
		t.Fatalf("patch of their own: %d %s", r.Code, r.Body)
	}
	if r := f.doAs(other, "DELETE", base+"/"+mine, nil); r.Code != 204 {
		t.Fatalf("delete of their own: %d", r.Code)
	}
}
