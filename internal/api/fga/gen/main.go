// Command gen vendors Supabase Studio's FGA requirements as internal/api/fga/requirements.json.
//
// The source is packages/api-types/types/fga-requirements.ts of github.com/supabase/supabase
// (Apache-2.0), which Studio's useGrant reads: for each "METHOD /path" key, a list of groups of
// permission ids, where a caller needs every id of at least one group. The file is generated from
// hosted's OpenAPI specs (x-fga-permissions) and is plain data, so this program reads the one
// object literal it holds and stops on anything else.
//
// Usage, from the repository root (the file comes from a checkout of supabase/supabase):
//
//	git -C <checkout> show <commit>:packages/api-types/types/fga-requirements.ts > /tmp/fga-requirements.ts
//	go run ./internal/api/fga/gen -src /tmp/fga-requirements.ts -commit <full 40-character commit> -out internal/api/fga/requirements.json
//
// The commit is recorded in the output. A test in internal/api/fga fails when it no longer
// matches studio.tag of internal/versions/versions.yaml, so a Studio bump forces a new run.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// SourcePath is where the requirements live in supabase/supabase.
const SourcePath = "packages/api-types/types/fga-requirements.ts"

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// File is the content of requirements.json.
type File struct {
	Source       string `json:"source"`
	Commit       string `json:"commit"`
	SourceSHA256 string `json:"source_sha256"`
	License      string `json:"license"`
	// Requirements maps "METHOD /path" to groups of permission ids (OR between groups, AND within one).
	Requirements map[string][][]string `json:"requirements"`
}

func main() {
	src := flag.String("src", "", "path of fga-requirements.ts, or - for standard input")
	commit := flag.String("commit", "", "full commit of supabase/supabase that the file was read at")
	out := flag.String("out", "", "file to write; standard output when empty")
	flag.Parse()
	if err := run(*src, *commit, *out); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func run(srcPath, commit, outPath string) error {
	if srcPath == "" {
		return fmt.Errorf("-src is required")
	}
	if !commitRe.MatchString(commit) {
		return fmt.Errorf("-commit must be a full 40-character lower-case commit, got %q", commit)
	}
	var ts []byte
	var err error
	if srcPath == "-" {
		ts, err = readAll(os.Stdin)
	} else {
		ts, err = os.ReadFile(srcPath)
	}
	if err != nil {
		return err
	}
	b, err := Generate(string(ts), commit)
	if err != nil {
		return err
	}
	if outPath == "" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(outPath, b, 0o644)
}

func readAll(f *os.File) ([]byte, error) {
	var sb strings.Builder
	buf := make([]byte, 1<<16)
	for {
		n, err := f.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return []byte(sb.String()), nil
		}
	}
}

// Generate returns the content of requirements.json for the TypeScript source ts read at commit.
func Generate(ts, commit string) ([]byte, error) {
	reqs, err := Parse(ts)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(ts))
	f := File{
		Source: SourcePath, Commit: commit, SourceSHA256: hex.EncodeToString(sum[:]),
		License:      "Apache-2.0, Copyright Supabase, Inc.",
		Requirements: reqs,
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Parse reads the fgaRequirements object literal.
func Parse(ts string) (map[string][][]string, error) {
	const head = "export const fgaRequirements = {"
	i := strings.Index(ts, head)
	if i < 0 {
		return nil, fmt.Errorf("fgaRequirements not found")
	}
	p := &parser{s: ts, i: i + len(head)}
	out := map[string][][]string{}
	for {
		p.skip()
		if p.eof() {
			return nil, p.errf("object not closed")
		}
		if p.s[p.i] == '}' {
			break
		}
		key, err := p.str()
		if err != nil {
			return nil, err
		}
		if err := p.expect(':'); err != nil {
			return nil, err
		}
		groups, err := p.groups()
		if err != nil {
			return nil, err
		}
		if _, dup := out[key]; dup {
			return nil, p.errf("duplicate key %q", key)
		}
		out[key] = groups
		p.skip()
		if !p.eof() && p.s[p.i] == ',' {
			p.i++
		}
	}
	if !strings.HasPrefix(strings.TrimSpace(ts[p.i+1:]), "as const") {
		return nil, p.errf("the object is not followed by `as const`")
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("fgaRequirements is empty")
	}
	return out, nil
}

type parser struct {
	s string
	i int
}

func (p *parser) eof() bool { return p.i >= len(p.s) }

func (p *parser) errf(format string, a ...any) error {
	line := 1 + strings.Count(p.s[:min(p.i, len(p.s))], "\n")
	return fmt.Errorf("fga-requirements.ts line %d: "+format, append([]any{line}, a...)...)
}

// skip passes white space and comments.
func (p *parser) skip() {
	for !p.eof() {
		switch {
		case strings.ContainsRune(" \t\r\n", rune(p.s[p.i])):
			p.i++
		case strings.HasPrefix(p.s[p.i:], "//"):
			for !p.eof() && p.s[p.i] != '\n' {
				p.i++
			}
		case strings.HasPrefix(p.s[p.i:], "/*"):
			j := strings.Index(p.s[p.i:], "*/")
			if j < 0 {
				p.i = len(p.s)
				return
			}
			p.i += j + 2
		default:
			return
		}
	}
}

func (p *parser) expect(c byte) error {
	p.skip()
	if p.eof() || p.s[p.i] != c {
		return p.errf("expected %q", c)
	}
	p.i++
	return nil
}

// str reads a single-quoted string without escapes.
func (p *parser) str() (string, error) {
	p.skip()
	if p.eof() || p.s[p.i] != '\'' {
		return "", p.errf("expected a single-quoted string")
	}
	j := strings.IndexByte(p.s[p.i+1:], '\'')
	if j < 0 {
		return "", p.errf("unterminated string")
	}
	v := p.s[p.i+1 : p.i+1+j]
	if strings.ContainsAny(v, "\\\n") {
		return "", p.errf("unsupported string %q", v)
	}
	p.i += j + 2
	return v, nil
}

// groups reads [[ 'a', 'b' ], [ 'c' ]].
func (p *parser) groups() ([][]string, error) {
	if err := p.expect('['); err != nil {
		return nil, err
	}
	var out [][]string
	for {
		p.skip()
		if !p.eof() && p.s[p.i] == ']' {
			p.i++
			return out, nil
		}
		if err := p.expect('['); err != nil {
			return nil, err
		}
		var g []string
		for {
			p.skip()
			if !p.eof() && p.s[p.i] == ']' {
				p.i++
				break
			}
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			g = append(g, s)
			p.skip()
			if !p.eof() && p.s[p.i] == ',' {
				p.i++
			}
		}
		if len(g) == 0 {
			return nil, p.errf("empty group")
		}
		out = append(out, g)
		p.skip()
		if !p.eof() && p.s[p.i] == ',' {
			p.i++
		}
	}
}
