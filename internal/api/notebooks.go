package api

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/supavise/supavise/internal/members"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
)

// Notebooks. Studio's Explorer keeps a notebook as a saved item of type "notebook" behind
// /platform/projects/{ref}/content; the v2 Management API (the MCP server's notebook tools, the
// CLI) serves the same rows in hosted's JSON:API shapes:
//
//	GET    /v2/projects/{ref}/notebooks        cursor-paginated list, bodies left out
//	POST   /v2/projects/{ref}/notebooks        create
//	GET    /v2/projects/{ref}/notebooks/{id}   one notebook with its cells
//	PATCH  /v2/projects/{ref}/notebooks/{id}   change attributes, or replace the cells
//	DELETE /v2/projects/{ref}/notebooks/{id}
//
// The stored body is Studio's wire shape ({schema_version: 1, cells: [{_tag, _id, ...}]}), so an
// edit made in either place shows in the other. This file translates: markdown_cell, database_cell
// and log_cell on Studio's side are markdown, database and log on the API's, a chart's y_series is
// a list of column names in Studio and a list of {column} objects in the API, and a time range's
// _tag is absolute_time_range or relative_time_range in Studio and a type in the API.
//
// The server assigns cell ids, on this API and on Studio's PUT alike. A cell that echoes the id of
// a cell of the stored notebook keeps it; any other id is replaced.

const (
	notebookType       = "notebook"
	notebookVisibility = "project"
	notebookSchema     = 1
	notebookPageSize   = 20
	notebookMaxPage    = 100
	// defaultRowLimit is the row_limit of a database cell that leaves it out.
	defaultRowLimit = 100
	maxChartSeries  = 3
)

func (s *Server) routesNotebooks(add func(string, handlerFunc)) {
	add("GET /v2/projects/{ref}/notebooks", s.listNotebooks)
	add("POST /v2/projects/{ref}/notebooks", s.createNotebook)
	add("GET /v2/projects/{ref}/notebooks/{id}", s.getNotebook)
	add("PATCH /v2/projects/{ref}/notebooks/{id}", s.updateNotebook)
	add("DELETE /v2/projects/{ref}/notebooks/{id}", s.deleteNotebook)
}

// nbErr is an error in the v2 envelope with a code of the spec's APIErrorObject.
func nbErr(status int, code, format string, args ...any) *Error {
	e := errf(status, format, args...)
	e.V2Code = code
	return e
}

func nbBad(format string, args ...any) *Error {
	return nbErr(http.StatusBadRequest, "bad_request", format, args...)
}

func errNotebookNotFound() *Error {
	return nbErr(http.StatusNotFound, "notebook_not_found", "Notebook not found")
}

// ---- cells: the API's shape to Studio's and back ----

func objectOf(v any, what string) (map[string]any, *Error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, nbBad("%s must be an object", what)
	}
	return m, nil
}

func optString(m map[string]any, key, what string) (string, bool, *Error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, nbBad("%s.%s must be a string", what, key)
	}
	return s, true, nil
}

func reqString(m map[string]any, key, what string) (string, *Error) {
	s, ok, err := optString(m, key, what)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nbBad("%s.%s is required", what, key)
	}
	return s, nil
}

// positiveInt reads a JSON number that is a whole number above zero.
func positiveInt(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || f < 1 || f > 9007199254740991 {
		return 0, false
	}
	return int64(f), true
}

func oneOf(s string, options ...string) bool {
	for _, o := range options {
		if s == o {
			return true
		}
	}
	return false
}

// chartFromAPI checks a chart of the API and returns it as Studio stores it.
func chartFromAPI(v any, what string) (map[string]any, *Error) {
	m, err := objectOf(v, what)
	if err != nil {
		return nil, err
	}
	typ, e := reqString(m, "type", what)
	if e != nil {
		return nil, e
	}
	if !oneOf(typ, "bar", "line") {
		return nil, nbBad("%s.type must be bar or line", what)
	}
	x, e := reqString(m, "x_column", what)
	if e != nil {
		return nil, e
	}
	scale, e := reqString(m, "scale", what)
	if e != nil {
		return nil, e
	}
	if !oneOf(scale, "linear", "log") {
		return nil, nbBad("%s.scale must be linear or log", what)
	}
	cum, ok1 := m["cumulative"].(bool)
	labels, ok2 := m["show_labels"].(bool)
	if !ok1 || !ok2 {
		return nil, nbBad("%s.cumulative and %s.show_labels must be booleans", what, what)
	}
	raw, ok := m["y_series"].([]any)
	if !ok {
		return nil, nbBad("%s.y_series must be an array", what)
	}
	if len(raw) > maxChartSeries {
		return nil, nbBad("%s.y_series takes at most %d series", what, maxChartSeries)
	}
	series := make([]any, 0, len(raw))
	for i, it := range raw {
		sm, err := objectOf(it, what+".y_series["+strconv.Itoa(i)+"]")
		if err != nil {
			return nil, err
		}
		col, e := reqString(sm, "column", what+".y_series")
		if e != nil {
			return nil, e
		}
		series = append(series, col)
	}
	return map[string]any{"type": typ, "x_column": x, "y_series": series, "scale": scale, "cumulative": cum, "show_labels": labels}, nil
}

// chartToAPI is chartFromAPI backwards, for a stored chart.
func chartToAPI(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	series := []any{}
	if raw, ok := m["y_series"].([]any); ok {
		for _, it := range raw {
			switch c := it.(type) {
			case string:
				series = append(series, map[string]any{"column": c})
			case map[string]any:
				series = append(series, map[string]any{"column": c["column"]})
			}
		}
	}
	scale := "linear"
	if s, _ := m["scale"].(string); s != "" {
		scale = s
	}
	cum, _ := m["cumulative"].(bool)
	labels, _ := m["show_labels"].(bool)
	return map[string]any{"type": m["type"], "x_column": m["x_column"], "y_series": series, "scale": scale, "cumulative": cum, "show_labels": labels}
}

func timeRangeFromAPI(v any, what string) (map[string]any, *Error) {
	m, err := objectOf(v, what)
	if err != nil {
		return nil, err
	}
	typ, e := reqString(m, "type", what)
	if e != nil {
		return nil, e
	}
	switch typ {
	case "absolute":
		start, e := reqString(m, "start", what)
		if e != nil {
			return nil, e
		}
		end, e := reqString(m, "end", what)
		if e != nil {
			return nil, e
		}
		ts, err1 := time.Parse(time.RFC3339Nano, start)
		te, err2 := time.Parse(time.RFC3339Nano, end)
		if err1 != nil || err2 != nil {
			return nil, nbBad("%s.start and %s.end must be ISO 8601 date-times", what, what)
		}
		if !te.After(ts) {
			return nil, nbBad("%s.end must be later than %s.start", what, what)
		}
		return map[string]any{"_tag": "absolute_time_range", "start": start, "end": end}, nil
	case "relative":
		unit, e := reqString(m, "unit", what)
		if e != nil {
			return nil, e
		}
		if !oneOf(unit, "minute", "hour", "day", "week", "month", "year") {
			return nil, nbBad("%s.unit must be minute, hour, day, week, month or year", what)
		}
		amount, ok := positiveInt(m["amount"])
		if !ok {
			return nil, nbBad("%s.amount must be a positive integer", what)
		}
		return map[string]any{"_tag": "relative_time_range", "unit": unit, "amount": amount}, nil
	}
	return nil, nbBad("%s.type must be absolute or relative", what)
}

func timeRangeToAPI(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if m["_tag"] == "absolute_time_range" {
		return map[string]any{"type": "absolute", "start": m["start"], "end": m["end"]}
	}
	return map[string]any{"type": "relative", "unit": m["unit"], "amount": m["amount"]}
}

// cellFromAPI checks one cell of a request and returns it as Studio stores it (without an _id) and
// the id the request gave it, if any.
func cellFromAPI(raw any, idx int) (cell map[string]any, id string, err *Error) {
	what := "content.cells[" + strconv.Itoa(idx) + "]"
	m, err := objectOf(raw, what)
	if err != nil {
		return nil, "", err
	}
	if id, _, err = optString(m, "id", what); err != nil {
		return nil, "", err
	}
	typ, err := reqString(m, "type", what)
	if err != nil {
		return nil, "", err
	}
	switch typ {
	case "markdown":
		text, err := reqString(m, "text", what)
		if err != nil {
			return nil, "", err
		}
		return map[string]any{"_tag": "markdown_cell", "text": text}, id, nil
	case "database", "log":
		cell = map[string]any{}
		sql, err := reqString(m, "sql", what)
		if err != nil {
			return nil, "", err
		}
		cell["sql"] = sql
		if typ == "database" {
			cell["_tag"] = "database_cell"
			cell["row_limit"] = int64(defaultRowLimit)
			if v, ok := m["row_limit"]; ok && v != nil {
				n, ok := positiveInt(v)
				if !ok {
					return nil, "", nbBad("%s.row_limit must be a positive integer", what)
				}
				cell["row_limit"] = n
			}
			if db, ok, err := optString(m, "database_identifier", what); err != nil {
				return nil, "", err
			} else if ok && db != "" {
				cell["database_identifier"] = db
			}
		} else {
			cell["_tag"] = "log_cell"
			if _, ok := m["time_range"]; !ok {
				return nil, "", nbBad("%s.time_range is required", what)
			}
			tr, err := timeRangeFromAPI(m["time_range"], what+".time_range")
			if err != nil {
				return nil, "", err
			}
			cell["time_range"] = tr
		}
		if t, ok, err := optString(m, "title", what); err != nil {
			return nil, "", err
		} else if ok {
			cell["title"] = t
		}
		if v, ok, err := optString(m, "view", what); err != nil {
			return nil, "", err
		} else if ok {
			if !oneOf(v, "table", "chart") {
				return nil, "", nbBad("%s.view must be table or chart", what)
			}
			cell["view"] = v
		}
		if c, ok := m["chart"]; ok && c != nil {
			ch, err := chartFromAPI(c, what+".chart")
			if err != nil {
				return nil, "", err
			}
			cell["chart"] = ch
		}
		return cell, id, nil
	}
	return nil, "", nbBad("%s.type must be markdown, database or log", what)
}

// cellToAPI turns a stored cell into the API's. A cell of a tag nobody knows is left out.
func cellToAPI(c map[string]any) map[string]any {
	out := map[string]any{"id": c["_id"]}
	switch c["_tag"] {
	case "markdown_cell":
		out["type"], out["text"] = "markdown", c["text"]
		return out
	case "database_cell":
		out["type"], out["sql"] = "database", c["sql"]
		if n, ok := c["row_limit"].(float64); ok && n >= 1 {
			out["row_limit"] = n
		} else {
			out["row_limit"] = defaultRowLimit
		}
		if db, _ := c["database_identifier"].(string); db != "" {
			out["database_identifier"] = db
		}
	case "log_cell":
		out["type"], out["sql"] = "log", c["sql"]
		if tr := timeRangeToAPI(c["time_range"]); tr != nil {
			out["time_range"] = tr
		}
	default:
		return nil
	}
	if t, ok := c["title"].(string); ok {
		out["title"] = t
	}
	if v, ok := c["view"].(string); ok {
		out["view"] = v
	}
	if ch := chartToAPI(c["chart"]); ch != nil {
		out["chart"] = ch
	}
	return out
}

// storedCells reads the cells of a stored notebook body.
func storedCells(body []byte) []map[string]any {
	var b struct {
		Cells []map[string]any `json:"cells"`
	}
	if len(body) == 0 || json.Unmarshal(body, &b) != nil {
		return nil
	}
	return b.Cells
}

// withCellIDs builds the stored body of a notebook from cells (Studio's shape) and the ids each
// asked to keep. An id of a cell of the stored notebook (known) is kept, anything else is
// replaced by a new one; an id that two cells ask for is refused.
func withCellIDs(cells []map[string]any, asked []string, known map[string]bool) ([]byte, *Error) {
	seen := map[string]bool{}
	list := make([]any, 0, len(cells))
	for i, c := range cells {
		id := asked[i]
		if id != "" {
			if seen[id] {
				return nil, nbErr(http.StatusBadRequest, "notebook_cell_duplicate", "The request repeats the cell id %q", id)
			}
			seen[id] = true
		}
		list = append(list, c)
	}
	for i, c := range cells {
		if id := asked[i]; id != "" && known[id] {
			c["_id"] = id
			continue
		}
		c["_id"] = secrets.NewUUID()
	}
	return mustJSON(map[string]any{"schema_version": notebookSchema, "cells": list}), nil
}

// cellsFromAPI checks the content of a request and returns the stored body. known is the set of
// cell ids the notebook has now; unknownIsError refuses a request that echoes any other id (PATCH).
func cellsFromAPI(content any, known map[string]bool, unknownIsError bool) ([]byte, *Error) {
	cm, err := objectOf(content, "content")
	if err != nil {
		return nil, err
	}
	raw, ok := cm["cells"].([]any)
	if !ok {
		return nil, nbBad("content.cells must be an array")
	}
	cells := make([]map[string]any, 0, len(raw))
	asked := make([]string, 0, len(raw))
	for i, r := range raw {
		c, id, err := cellFromAPI(r, i)
		if err != nil {
			return nil, err
		}
		if unknownIsError && id != "" && !known[id] {
			return nil, nbErr(http.StatusBadRequest, "notebook_cell_unknown", "The notebook has no cell %q", id)
		}
		cells = append(cells, c)
		asked = append(asked, id)
	}
	return withCellIDs(cells, asked, known)
}

// studioNotebookBody checks the content Studio sends for a notebook and returns the body to store:
// the same cells with server-assigned ids.
func studioNotebookBody(content any, cur *Content) ([]byte, *Error) {
	m, ok := content.(map[string]any)
	if !ok {
		return nil, errf(http.StatusBadRequest, "A notebook's content must be an object with schema_version and cells")
	}
	if v, ok := m["schema_version"].(float64); !ok || v != notebookSchema {
		return nil, errf(http.StatusBadRequest, "A notebook's content must have schema_version 1")
	}
	raw, ok := m["cells"].([]any)
	if !ok {
		return nil, errf(http.StatusBadRequest, "A notebook's content must have a cells array")
	}
	cells := make([]map[string]any, 0, len(raw))
	asked := make([]string, 0, len(raw))
	for i, r := range raw {
		c, ok := r.(map[string]any)
		if !ok || !oneOf(strOf(c["_tag"]), "markdown_cell", "database_cell", "log_cell") {
			return nil, errf(http.StatusBadRequest, "cells[%d] must be a markdown_cell, database_cell or log_cell", i)
		}
		cp := make(map[string]any, len(c))
		for k, v := range c {
			cp[k] = v
		}
		id := strOf(cp["_id"])
		delete(cp, "_id")
		cells = append(cells, cp)
		asked = append(asked, id)
	}
	known := map[string]bool{}
	if cur != nil {
		for _, c := range storedCells(cur.Body) {
			known[strOf(c["_id"])] = true
		}
	}
	body, err := withCellIDs(cells, asked, known)
	if err != nil {
		err.V2Code = ""
		return nil, err
	}
	return body, nil
}

func strOf(v any) string { s, _ := v.(string); return s }

// ---- resources ----

// userRef is the {id, username} object of a profile, nil for one that no longer exists.
func (s *Server) userRef(r *http.Request, id int64) any {
	u, err := s.store.GetUserByID(r.Context(), id)
	if err != nil {
		return nil
	}
	return map[string]any{"id": id, "username": u.Username}
}

func (s *Server) notebookURL(p *registry.Project, id string) string {
	return s.cfg.DashboardURL() + "/project/" + p.Ref + "/explorer/notebook/" + id
}

func (s *Server) notebookResource(r *http.Request, p *registry.Project, c *Content, withContent bool) map[string]any {
	attrs := map[string]any{
		"name": c.Name, "description": nil, "favorite": c.Favorite,
		"inserted_at": ts(c.InsertedAt), "updated_at": ts(c.UpdatedAt),
		"owner": s.userRef(r, c.OwnerID), "updated_by": s.userRef(r, c.editor()),
		"url": s.notebookURL(p, c.ID),
	}
	if c.Description != "" {
		attrs["description"] = c.Description
	}
	if withContent {
		cells := []any{}
		for _, sc := range storedCells(c.Body) {
			if a := cellToAPI(sc); a != nil {
				cells = append(cells, a)
			}
		}
		attrs["content"] = map[string]any{"schema_version": notebookSchema, "cells": cells}
	}
	return map[string]any{"type": notebookType, "id": c.ID, "attributes": attrs}
}

// notebookOf loads the notebook of the request's {id}: 404 for an id that is none, of another
// project or of another type of saved item.
func (s *Server) notebookOf(r *http.Request, p *registry.Project, u *User) (*Content, error) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		return nil, errNotebookNotFound()
	}
	c, err := s.store.GetContent(r.Context(), p.Ref, id)
	if errors.Is(err, ErrNotFound) || (err == nil && (c.Type != notebookType || !visible(c, u))) {
		return nil, errNotebookNotFound()
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// attributesOf reads the request's data.attributes.
func attributesOf(r *http.Request) (map[string]any, *Error) {
	in, err := jsonBody(r)
	if err != nil {
		return nil, nbBad("invalid request body")
	}
	data, e := objectOf(in["data"], "data")
	if e != nil {
		return nil, e
	}
	if t, ok := data["type"].(string); ok && t != notebookType {
		return nil, nbBad(`data.type must be "notebook"`)
	}
	return objectOf(data["attributes"], "data.attributes")
}

// textAttrs reads name, description and favorite from attributes into c; a missing one is left.
func textAttrs(attrs map[string]any, c *Content) *Error {
	if v, ok := attrs["name"]; ok {
		n, ok := v.(string)
		if !ok || strings.TrimSpace(n) == "" || utf8.RuneCountInString(n) > 255 {
			return nbBad("data.attributes.name must be 1 to 255 characters")
		}
		c.Name = n
	}
	if v, ok := attrs["description"]; ok && v != nil {
		d, ok := v.(string)
		if !ok || utf8.RuneCountInString(d) > 10000 {
			return nbBad("data.attributes.description must be a string of at most 10000 characters")
		}
		c.Description = d
	}
	if v, ok := attrs["favorite"]; ok {
		f, ok := v.(bool)
		if !ok {
			return nbBad("data.attributes.favorite must be a boolean")
		}
		c.Favorite = f
	}
	return nil
}

func (s *Server) createNotebook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	u, err := s.currentUser(r)
	if err != nil {
		return err
	}
	attrs, e := attributesOf(r)
	if e != nil {
		return e
	}
	if _, ok := attrs["name"]; !ok {
		return nbBad("data.attributes.name is required")
	}
	c := &Content{Ref: p.Ref, OwnerID: u.ID, UpdatedBy: u.ID, Type: notebookType, Visibility: notebookVisibility}
	if e := textAttrs(attrs, c); e != nil {
		return e
	}
	content, ok := attrs["content"]
	if !ok {
		return nbBad("data.attributes.content is required")
	}
	if c.Body, e = cellsFromAPI(content, nil, false); e != nil {
		return e
	}
	if err := s.requireContent(r, p, u, members.ActCreate, notebookType, notebookVisibility, u.ID); err != nil {
		return err
	}
	if err := s.store.UpsertContent(r.Context(), c); err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": s.notebookResource(r, p, c, true)})
	return nil
}

func (s *Server) getNotebook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	u, err := s.currentUser(r)
	if err != nil {
		return err
	}
	c, err := s.notebookOf(r, p, u)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": s.notebookResource(r, p, c, true)})
	return nil
}

func (s *Server) updateNotebook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	u, err := s.currentUser(r)
	if err != nil {
		return err
	}
	c, err := s.notebookOf(r, p, u)
	if err != nil {
		return err
	}
	if err := s.requireContent(r, p, u, members.ActUpdate, notebookType, c.Visibility, c.OwnerID); err != nil {
		return err
	}
	attrs, e := attributesOf(r)
	if e != nil {
		return e
	}
	if e := textAttrs(attrs, c); e != nil {
		return e
	}
	if content, ok := attrs["content"]; ok {
		known := map[string]bool{}
		for _, sc := range storedCells(c.Body) {
			known[strOf(sc["_id"])] = true
		}
		if c.Body, e = cellsFromAPI(content, known, true); e != nil {
			return e
		}
	}
	c.UpdatedBy = u.ID
	if err := s.store.UpsertContent(r.Context(), c); err != nil {
		return mapErr(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": s.notebookResource(r, p, c, true)})
	return nil
}

func (s *Server) deleteNotebook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	u, err := s.currentUser(r)
	if err != nil {
		return err
	}
	c, err := s.notebookOf(r, p, u)
	if err != nil {
		return err
	}
	if err := s.requireContent(r, p, u, members.ActDelete, notebookType, c.Visibility, c.OwnerID); err != nil {
		return err
	}
	if _, err := s.store.DeleteContent(r.Context(), p.Ref, u.ID, []string{c.ID}); err != nil {
		return err
	}
	writeNoContent(w)
	return nil
}

// ---- the list ----

var notebookSorts = map[string]func(a, b *Content) bool{
	"name":         func(a, b *Content) bool { return strings.ToLower(a.Name) < strings.ToLower(b.Name) },
	"-name":        func(a, b *Content) bool { return strings.ToLower(a.Name) > strings.ToLower(b.Name) },
	"inserted_at":  func(a, b *Content) bool { return a.InsertedAt.Before(b.InsertedAt) },
	"-inserted_at": func(a, b *Content) bool { return a.InsertedAt.After(b.InsertedAt) },
}

func (s *Server) listNotebooks(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	u, err := s.currentUser(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	size := notebookPageSize
	if v := q.Get("page[size]"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > notebookMaxPage {
			return nbBad("page[size] must be a number from 1 to %d", notebookMaxPage)
		}
		size = n
	}
	sortKey := q.Get("sort")
	if sortKey == "" {
		sortKey = "-inserted_at"
	}
	less, ok := notebookSorts[sortKey]
	if !ok {
		return nbErr(http.StatusBadRequest, "notebook_sort_invalid", "sort must be name, -name, inserted_at or -inserted_at")
	}
	after, before := q.Get("page[after]"), q.Get("page[before]")
	if after != "" && before != "" {
		return nbBad("page[after] and page[before] cannot be used together")
	}
	items, err := s.store.ListContent(r.Context(), p.Ref, ContentQuery{Type: notebookType, Name: q.Get("filter[name]")})
	if err != nil {
		return err
	}
	all := make([]*Content, 0, len(items))
	for i := range items {
		if visible(&items[i], u) {
			all = append(all, &items[i])
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if less(all[i], all[j]) {
			return true
		}
		if less(all[j], all[i]) {
			return false
		}
		return all[i].ID < all[j].ID
	})
	index := func(id string) int {
		for i, c := range all {
			if c.ID == id {
				return i
			}
		}
		return -1
	}
	start, end := 0, len(all)
	switch {
	case after != "":
		i := index(after)
		if i < 0 {
			return nbBad("page[after] is not the id of a notebook of this list")
		}
		start = i + 1
		end = min(start+size, len(all))
	case before != "":
		i := index(before)
		if i < 0 {
			return nbBad("page[before] is not the id of a notebook of this list")
		}
		end = i
		start = max(end-size, 0)
	default:
		end = min(size, len(all))
	}
	page := all[start:end]
	data := make([]any, 0, len(page))
	for _, c := range page {
		data = append(data, s.notebookResource(r, p, c, false))
	}
	link := func(extra url.Values) string {
		v := url.Values{"page[size]": {strconv.Itoa(size)}}
		if q.Get("sort") != "" {
			v.Set("sort", sortKey)
		}
		if n := q.Get("filter[name]"); n != "" {
			v.Set("filter[name]", n)
		}
		for k, vs := range extra {
			v[k] = vs
		}
		// Brackets stay readable in the path, as in hosted's examples.
		enc := strings.NewReplacer("%5B", "[", "%5D", "]").Replace(v.Encode())
		return "/v2/projects/" + p.Ref + "/notebooks?" + enc
	}
	links := map[string]any{"first": link(nil), "prev": nil, "next": nil, "last": nil}
	if start > 0 && len(page) > 0 {
		links["prev"] = link(url.Values{"page[before]": {page[0].ID}})
	}
	if end < len(all) && len(page) > 0 {
		links["next"] = link(url.Values{"page[after]": {page[len(page)-1].ID}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "links": links})
	return nil
}
