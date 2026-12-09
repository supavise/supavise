package logs

import "strings"

// Hydrate adds the fields of a record that are derived on read instead of stored, so that the
// query string of a request is stored once. Only edge_logs has any: a missing message becomes
// "METHOD status path?search 12ms", and request.url is built from the host, path and search (with
// https: the scheme is not recorded). request.search may be stored with or without its "?". The
// other streams store their message. Calling it again changes nothing.
func Hydrate(r *Record) {
	if r.Stream != Edge {
		return
	}
	method, path := r.Attrs["request.method"], r.Attrs["request.path"]
	if method == "" && path == "" {
		return // not a request: a notice of the writer, which carries its own message
	}
	search := r.Attrs["request.search"]
	if search != "" && !strings.HasPrefix(search, "?") {
		search = "?" + search
	}
	if r.Message == "" {
		parts := make([]string, 0, 4)
		for _, p := range []string{method, r.Attrs["response.status_code"], path + search} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if ms := r.Attrs["response.origin_time"]; ms != "" {
			parts = append(parts, ms+"ms")
		}
		r.Message = strings.Join(parts, " ")
	}
	if host := r.Attrs["request.host"]; host != "" && r.Attrs["request.url"] == "" {
		r.Attrs["request.url"] = "https://" + host + path + search
	}
}
