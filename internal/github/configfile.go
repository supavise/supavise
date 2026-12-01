package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// A repository's Supabase config is one of three files in supabase/. Supabase CLI 3.4 writes
// config.jsonc from `supabase init`; older projects have config.toml. The CLI reads
// config.json or config.jsonc before config.toml when both exist, and refuses a project that has
// both config.json and config.jsonc (packages/config/docs/cli-config-loading.md in supabase/cli).
// The keys are the same in every format.
const (
	configTOML  = "config.toml"
	configJSON  = "config.json"
	configJSONC = "config.jsonc"
)

// configCandidates lists the names to look for, in the order the reader asks for them.
var configCandidates = []string{configJSONC, configJSON, configTOML}

// pickConfigFile chooses the config file among the ones a repository has, the way the CLI does:
// config.json or config.jsonc beats config.toml, and having both JSON files is an error. It
// returns "" when the repository has none.
func pickConfigFile(has func(name string) bool) (string, error) {
	jsonc, js, toml := has(configJSONC), has(configJSON), has(configTOML)
	switch {
	case jsonc && js:
		return "", errors.New("supabase/config.json and supabase/config.jsonc both exist: keep one, as the Supabase CLI does")
	case jsonc:
		return configJSONC, nil
	case js:
		return configJSON, nil
	case toml:
		return configTOML, nil
	}
	return "", nil
}

// ParseConfigFile parses a config file by its name: config.toml as TOML, config.json and
// config.jsonc as JSON with comments and trailing commas. The result has the shape ParseConfig
// returns, so the same plan applies to every format. The "$schema" key of a JSON file names the
// schema and configures nothing.
func ParseConfigFile(name string, b []byte) (map[string]any, error) {
	switch name {
	case configJSON, configJSONC:
		return parseJSONC(b)
	default:
		return ParseConfig(b)
	}
}

func parseJSONC(b []byte) (map[string]any, error) {
	clean := stripJSONC(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	dec := json.NewDecoder(bytes.NewReader(clean))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the top-level object")
	}
	if doc == nil {
		return nil, errors.New("the top level must be an object")
	}
	delete(doc, "$schema")
	return normalizeJSON(doc).(map[string]any), nil
}

// normalizeJSON gives numbers the types the TOML decoder gives them: int64 for a whole number,
// float64 for the rest, which is what asInt and asNumberString expect.
func normalizeJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalizeJSON(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = normalizeJSON(e)
		}
		return x
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

// stripJSONC removes // and /* */ comments and the commas before a closing } or ], and leaves
// string contents alone.
func stripJSONC(in []byte) []byte {
	var out bytes.Buffer
	for i := 0; i < len(in); {
		c := in[i]
		switch {
		case c == '"':
			j := i + 1
			for j < len(in) && in[j] != '"' {
				if in[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(in) {
				j = len(in) - 1
			}
			out.Write(in[i : j+1])
			i = j + 1
		case c == '/' && i+1 < len(in) && in[i+1] == '/':
			for i < len(in) && in[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(in) && in[i+1] == '*':
			end := bytes.Index(in[i+2:], []byte("*/"))
			if end < 0 {
				i = len(in)
			} else {
				i += end + 4
			}
			out.WriteByte(' ')
		default:
			out.WriteByte(c)
			i++
		}
	}
	return dropTrailingCommas(out.Bytes())
}

func dropTrailingCommas(in []byte) []byte {
	var out bytes.Buffer
	for i := 0; i < len(in); {
		c := in[i]
		switch c {
		case '"':
			j := i + 1
			for j < len(in) && in[j] != '"' {
				if in[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(in) {
				j = len(in) - 1
			}
			out.Write(in[i : j+1])
			i = j + 1
		case ',':
			j := i + 1
			for j < len(in) && strings.IndexByte(" \t\r\n", in[j]) >= 0 {
				j++
			}
			if j < len(in) && (in[j] == '}' || in[j] == ']') {
				i++
				continue
			}
			out.WriteByte(c)
			i++
		default:
			out.WriteByte(c)
			i++
		}
	}
	return out.Bytes()
}
