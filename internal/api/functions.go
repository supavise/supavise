package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"regexp"
	"strings"

	"github.com/supavise/supavise/internal/registry"
)

// maxDeploy bounds one function upload (all files together).
const maxDeploy = 64 << 20

var slugRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

func (s *Server) routesFunctions(add func(string, handlerFunc)) {
	add("GET /v1/projects/{ref}/functions", s.listFunctions)
	add("PUT /v1/projects/{ref}/functions", s.bulkUpdateFunctions)
	add("DELETE /v1/projects/{ref}/functions", s.deleteAllFunctions)
	add("DELETE /v2/projects/{ref}/functions", s.deleteAllFunctions)
	add("POST /v1/projects/{ref}/functions", s.createFunction)
	add("POST /v1/projects/{ref}/functions/deploy", s.deployFunction)
	add("GET /v1/projects/{ref}/functions/{function_slug}", s.getFunction)
	add("PATCH /v1/projects/{ref}/functions/{function_slug}", s.updateFunction)
	add("DELETE /v1/projects/{ref}/functions/{function_slug}", s.deleteFunction)
	add("GET /v1/projects/{ref}/functions/{function_slug}/body", s.functionBody)
}

func fnStatus(f *Function) string {
	if f.Status == "" {
		return "ACTIVE"
	}
	return f.Status
}

// fnJSON is the function as the list/get/deploy responses carry it. The three
// schemas differ only in their enum types, so one map serves them all.
func fnJSON(f *Function) map[string]any {
	m := map[string]any{
		"id": f.ID, "slug": f.Slug, "name": f.Name, "status": fnStatus(f), "version": f.Version,
		"created_at": f.CreatedAt.UnixMilli(), "updated_at": f.UpdatedAt.UnixMilli(), "verify_jwt": f.VerifyJWT,
	}
	if f.EntrypointPath != "" {
		m["entrypoint_path"] = f.EntrypointPath
	}
	if f.ImportMapPath != "" {
		m["import_map_path"] = f.ImportMapPath
		m["import_map"] = true
	}
	return m
}

func (s *Server) listFunctions(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	fns, err := s.store.ListFunctions(r.Context(), p.Ref)
	if err != nil {
		return err
	}
	digests, err := digestsOf(r.Context(), s.store, p.Ref, fns)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(fns))
	for i := range fns {
		out = append(out, withDigest(fnJSON(&fns[i]), digests[fns[i].Slug]))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// fnResponse is the JSON of one function with its digest (ezbr_sha256, which Studio's merge page
// compares to tell a changed function from an unchanged one).
func (s *Server) fnResponse(ctx context.Context, f *Function) (map[string]any, error) {
	d, err := digestsOf(ctx, s.store, f.Ref, []Function{*f})
	if err != nil {
		return nil, err
	}
	return withDigest(fnJSON(f), d[f.Slug]), nil
}

func (s *Server) loadFunction(r *http.Request) (*registry.Project, *Function, error) {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return nil, nil, err
	}
	f, err := s.store.GetFunction(r.Context(), p.Ref, r.PathValue("function_slug"))
	if errors.Is(err, ErrNotFound) {
		return nil, nil, errf(http.StatusNotFound, "Function not found")
	}
	return p, f, err
}

func (s *Server) getFunction(w http.ResponseWriter, r *http.Request) error {
	_, f, err := s.loadFunction(r)
	if err != nil {
		return err
	}
	out, err := s.fnResponse(r.Context(), f)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) deleteFunction(w http.ResponseWriter, r *http.Request) error {
	p, f, err := s.loadFunction(r)
	if err != nil {
		return err
	}
	if err := s.store.DeleteFunction(r.Context(), p.Ref, f.Slug); err != nil {
		return mapErr(err)
	}
	if err := s.functionsChanged(r.Context(), p.Ref); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

// updateFunction changes metadata of a function (PATCH). A new body is deployed
// through the deploy route.
func (s *Server) updateFunction(w http.ResponseWriter, r *http.Request) error {
	p, f, err := s.loadFunction(r)
	if err != nil {
		return err
	}
	if isBundleUpload(r) {
		return s.updateFunctionBundle(w, r, p.Ref, f)
	}
	var in struct {
		Name       *string `json:"name"`
		VerifyJWT  *bool   `json:"verify_jwt"`
		Entrypoint *string `json:"entrypoint_path"`
		ImportMap  *string `json:"import_map_path"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.applyFunctionMeta(r.Context(), p.Ref, f, in.Name, in.VerifyJWT, in.Entrypoint, in.ImportMap); err != nil {
		return err
	}
	f.Ref = p.Ref
	if err := s.store.UpsertFunction(r.Context(), f, nil); err != nil {
		return err
	}
	if err := s.functionsChanged(r.Context(), p.Ref); err != nil {
		return err
	}
	out, err := s.fnResponse(r.Context(), f)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// applyFunctionMeta sets the metadata fields that are not nil on f; it stores nothing.
func (s *Server) applyFunctionMeta(ctx context.Context, ref string, f *Function, name *string, verifyJWT *bool, entrypoint, importMap *string) error {
	if s.fnHook != nil && (entrypoint != nil && *entrypoint != f.EntrypointPath || importMap != nil && *importMap != f.ImportMapPath) {
		// What the runtime serves is the bundle made at deploy time, which a change of these
		// two paths would not touch: refuse instead of recording something that is not true.
		if files, err := s.store.FunctionFiles(ctx, ref, f.Slug); err == nil && len(storedSources(files)) != len(files) {
			return errf(http.StatusBadRequest, "The entrypoint and the import map of a function are fixed when it is deployed, because this node bundles the uploaded sources then. Deploy the function again to change them.")
		}
	}
	if name != nil {
		f.Name = *name
	}
	if verifyJWT != nil {
		f.VerifyJWT = *verifyJWT
	}
	if entrypoint != nil {
		f.EntrypointPath = *entrypoint
	}
	if importMap != nil {
		f.ImportMapPath = *importMap
	}
	return nil
}

// bulkUpdateFunctions is PUT /v1/projects/{ref}/functions: the Supabase CLI sends it after it has
// deployed two or more functions, with the metadata of each. Hosted creates a function that does not
// exist and replaces the metadata of one that does, in one call and idempotently, and leaves "bumping
// the version" to the caller. Here a deploy is live and has bumped the version when it returns, so a
// function the body names keeps its version and takes the name, verify_jwt, entrypoint_path and
// import_map_path the body carries; a slug that is not deployed becomes a function with no sources,
// as POST on the same route makes it. The body is checked whole before anything changes.
func (s *Server) bulkUpdateFunctions(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	var in []struct {
		Slug       string  `json:"slug"`
		Name       *string `json:"name"`
		VerifyJWT  *bool   `json:"verify_jwt"`
		Entrypoint *string `json:"entrypoint_path"`
		ImportMap  *string `json:"import_map_path"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, it := range in {
		if !slugRe.MatchString(it.Slug) {
			return errf(http.StatusBadRequest, "Invalid function slug %q", it.Slug)
		}
		if seen[it.Slug] {
			return errf(http.StatusBadRequest, "The function %q is listed twice", it.Slug)
		}
		seen[it.Slug] = true
	}
	var fns, changed []*Function
	for _, it := range in {
		f, err := s.store.GetFunction(r.Context(), p.Ref, it.Slug)
		isNew := false
		switch {
		case errors.Is(err, ErrNotFound):
			f, isNew = &Function{Ref: p.Ref, Slug: it.Slug, Name: cmp.Or(deref(it.Name), it.Slug), Status: "ACTIVE", VerifyJWT: true}, true
		case err != nil:
			return err
		}
		was := *f
		if err := s.applyFunctionMeta(r.Context(), p.Ref, f, it.Name, it.VerifyJWT, it.Entrypoint, it.ImportMap); err != nil {
			return err
		}
		f.Ref = p.Ref
		fns = append(fns, f)
		// A function the body leaves as it is stays as it is, version included: the call is idempotent.
		if isNew || *f != was {
			changed = append(changed, f)
		}
	}
	for _, f := range changed {
		if err := s.store.UpsertFunction(r.Context(), f, nil); err != nil {
			return err
		}
	}
	if len(changed) > 0 {
		if err := s.functionsChanged(r.Context(), p.Ref); err != nil {
			return err
		}
	}
	out := make([]map[string]any, 0, len(fns))
	for _, f := range fns {
		got, err := s.store.GetFunction(r.Context(), p.Ref, f.Slug)
		if err != nil {
			return err
		}
		m, err := s.fnResponse(r.Context(), got)
		if err != nil {
			return err
		}
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"functions": out})
	return nil
}

// deleteAllFunctions is DELETE /v1/projects/{ref}/functions and its v2 twin: every Edge Function of
// the project goes, with its sources, and the runtime is told once.
func (s *Server) deleteAllFunctions(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	fns, err := s.store.ListFunctions(r.Context(), p.Ref)
	if err != nil {
		return err
	}
	for _, f := range fns {
		if err := s.store.DeleteFunction(r.Context(), p.Ref, f.Slug); err != nil {
			return mapErr(err)
		}
	}
	if len(fns) > 0 {
		if err := s.functionsChanged(r.Context(), p.Ref); err != nil {
			return err
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// createFunction is the legacy JSON create (no body upload).
func (s *Server) createFunction(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	var in struct {
		Slug       string `json:"slug"`
		Name       string `json:"name"`
		VerifyJWT  *bool  `json:"verify_jwt"`
		Entrypoint string `json:"entrypoint_path"`
		ImportMap  string `json:"import_map_path"`
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/json" || ct == "" {
		if err := decode(r, &in); err != nil {
			return err
		}
	} else {
		in.Slug = r.URL.Query().Get("slug")
		in.Name = r.URL.Query().Get("name")
		in.Entrypoint = r.URL.Query().Get("entrypoint_path")
		in.ImportMap = r.URL.Query().Get("import_map_path")
		in.VerifyJWT = queryVerifyJWT(r)
	}
	if !slugRe.MatchString(in.Slug) {
		return errf(http.StatusBadRequest, "Invalid function slug")
	}
	f := &Function{Ref: p.Ref, Slug: in.Slug, Name: cmp.Or(in.Name, in.Slug), Status: "ACTIVE", VerifyJWT: in.VerifyJWT == nil || *in.VerifyJWT,
		EntrypointPath: in.Entrypoint, ImportMapPath: in.ImportMap}
	var files []FunctionFile
	if isBundleUpload(r) {
		if in.Entrypoint == "" {
			return errf(http.StatusBadRequest, "entrypoint_path is required for a bundle")
		}
		if files, err = readBundle(r); err != nil {
			return err
		}
	}
	if err := s.store.UpsertFunction(r.Context(), f, files); err != nil {
		return err
	}
	if err := s.functionsChanged(r.Context(), p.Ref); err != nil {
		return err
	}
	out, err := s.fnResponse(r.Context(), f)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

// cleanFilePath makes a client file name safe to store: relative, no "..".
func cleanFilePath(name string) (string, bool) {
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", false
		}
	}
	n := path.Clean("/" + strings.ReplaceAll(name, "\\", "/"))
	n = strings.TrimPrefix(n, "/")
	return n, n != "" && n != "." && !strings.Contains(n, "..")
}

// deployFunction stores a multipart upload: a "metadata" JSON field and one "file"
// part per source file (file name = path inside the function).
func (s *Server) deployFunction(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return errf(http.StatusBadRequest, "Expected multipart/form-data")
	}
	var meta struct {
		EntrypointPath string `json:"entrypoint_path"`
		ImportMapPath  string `json:"import_map_path"`
		VerifyJWT      *bool  `json:"verify_jwt"`
		Name           string `json:"name"`
		// StaticPatterns are the files to embed in the bundle (config.toml static_files).
		StaticPatterns []string `json:"static_patterns"`
	}
	var files []FunctionFile
	var total int64
	haveMeta := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errf(http.StatusBadRequest, "Invalid multipart body: %v", err)
		}
		data, err := io.ReadAll(io.LimitReader(part, maxDeploy+1))
		if err != nil {
			return errf(http.StatusBadRequest, "Invalid multipart body: %v", err)
		}
		if total += int64(len(data)); total > maxDeploy {
			return errf(http.StatusRequestEntityTooLarge, "Function upload too large")
		}
		switch {
		case part.FormName() == "metadata":
			if err := json.Unmarshal(data, &meta); err != nil {
				return errf(http.StatusBadRequest, "Invalid metadata: %v", err)
			}
			haveMeta = true
		case partFileName(part) != "":
			// Part.FileName() keeps only the base name; function files keep their
			// directories (imports are relative).
			raw := partFileName(part)
			name, ok := cleanFilePath(raw)
			if !ok {
				return errf(http.StatusBadRequest, "Invalid file name %q", raw)
			}
			if name == BundleFileName || name == BundleInfoFileName {
				return errf(http.StatusBadRequest, "The file name %q is reserved", raw)
			}
			files = append(files, FunctionFile{Path: name, Content: data})
		}
	}
	if !haveMeta || meta.EntrypointPath == "" {
		return errf(http.StatusBadRequest, "metadata.entrypoint_path is required")
	}
	if len(files) == 0 {
		return errf(http.StatusBadRequest, "At least one file is required")
	}
	slug := cmp.Or(r.URL.Query().Get("slug"), slugFromName(meta.Name))
	if !slugRe.MatchString(slug) {
		return errf(http.StatusBadRequest, "Invalid function slug")
	}
	f, err := s.storeSources(r.Context(), p.Ref, sourceUpload{Slug: slug, Name: meta.Name, VerifyJWT: meta.VerifyJWT == nil || *meta.VerifyJWT,
		Entrypoint: meta.EntrypointPath, ImportMap: meta.ImportMapPath, Static: meta.StaticPatterns, Files: files})
	if err != nil {
		return err
	}
	out, err := s.fnResponse(r.Context(), f)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

// sourceUpload is a function's sources as an upload or a repository gives them.
type sourceUpload struct {
	Slug, Name string
	VerifyJWT  bool
	// Entrypoint and ImportMap are paths among Files (the import map may be empty).
	Entrypoint, ImportMap string
	Static                []string
	Files                 []FunctionFile
}

// storeSources stores the sources of a function. A node that runs Edge Functions serves bundles
// only (see internal/functions: a function run from source files could import other projects'
// files), so the sources are bundled in a sandbox first and stored together with the bundle. It
// tells the runtime afterwards.
func (s *Server) storeSources(ctx context.Context, ref string, u sourceUpload) (*Function, error) {
	entry, _ := cleanFilePath(u.Entrypoint)
	f := &Function{Ref: ref, Slug: u.Slug, Name: cmp.Or(u.Name, u.Slug), Status: "ACTIVE", VerifyJWT: u.VerifyJWT, EntrypointPath: entry}
	if u.ImportMap != "" {
		f.ImportMapPath, _ = cleanFilePath(u.ImportMap)
	}
	files := u.Files
	if s.fnHook != nil {
		if !hasFile(files, entry) {
			return nil, errf(http.StatusBadRequest, "The entrypoint %q is not among the uploaded files", entry)
		}
		var static []string
		for _, sp := range u.Static {
			if clean, ok := cleanFilePath(sp); ok {
				static = append(static, clean)
			}
		}
		bundled, err := s.bundleSources(ctx, SourceBundle{Ref: ref, Slug: u.Slug, Files: files,
			Entrypoint: entry, ImportMap: f.ImportMapPath, StaticPatterns: static})
		if err != nil {
			return nil, err
		}
		files = bundleStoredFiles(files, bundled)
	}
	if err := s.store.UpsertFunction(ctx, f, files); err != nil {
		return nil, err
	}
	if err := s.functionsChanged(ctx, ref); err != nil {
		return nil, err
	}
	return f, nil
}

func hasFile(files []FunctionFile, p string) bool {
	for _, f := range files {
		if f.Path == p {
			return true
		}
	}
	return false
}

// bundleSources has the node's hook bundle an upload of sources and turns its failures into
// the API's answers.
func (s *Server) bundleSources(ctx context.Context, in SourceBundle) (*BundledSource, error) {
	const hint = " Deploy a bundle instead: run `supabase functions deploy` with Docker running, which bundles the function on your machine and uploads the bundle."
	b, ok := s.fnHook.(SourceBundler)
	if !ok {
		return nil, errf(http.StatusNotImplemented, "This node cannot bundle uploaded sources."+hint)
	}
	res, err := b.BundleSources(ctx, in)
	var be *BundleError
	switch {
	case err == nil:
		return res, nil
	case errors.As(err, &be):
		return nil, errf(http.StatusBadRequest, "Could not bundle the function: %s", be.Msg)
	case errors.Is(err, ErrBundlingUnavailable):
		return nil, errf(http.StatusNotImplemented, "%v."+hint, err)
	case errors.Is(err, ErrBundlingBusy):
		return nil, errf(http.StatusTooManyRequests, "%v; try again in a minute", err)
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	s.log.Error("edge functions: bundling uploaded sources", "ref", in.Ref, "slug", in.Slug, "err", err)
	return nil, errf(http.StatusInternalServerError, "Bundling failed on this node: %v", err)
}

// partFileName returns the filename parameter of a part's Content-Disposition as sent.
func partFileName(p *multipart.Part) string {
	_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	if err != nil {
		return ""
	}
	return params["filename"]
}

func slugFromName(name string) string {
	return strings.Trim(regexp.MustCompile(`[^A-Za-z0-9_-]+`).ReplaceAllString(name, "-"), "-")
}

// functionBody returns the stored source files as multipart/form-data, the format
// `supabase functions download` reads.
func (s *Server) functionBody(w http.ResponseWriter, r *http.Request) error {
	p, f, err := s.loadFunction(r)
	if err != nil {
		return err
	}
	files, err := s.store.FunctionFiles(r.Context(), p.Ref, f.Slug)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, file := range storedSources(files) {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": file.Path}))
		h.Set("Content-Type", "application/octet-stream")
		part, err := mw.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := part.Write(file.Content); err != nil {
			return err
		}
	}
	if err := mw.Close(); err != nil {
		return err
	}
	writeRaw(w, http.StatusOK, mw.FormDataContentType(), buf.Bytes())
	return nil
}
