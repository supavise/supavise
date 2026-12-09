package logs

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStreams(t *testing.T) {
	all := Streams()
	if len(all) != 8 {
		t.Fatalf("streams: %v", all)
	}
	journal := 0
	for _, s := range all {
		if !Collected(s) {
			t.Errorf("%s is not collected", s)
		}
		if FromJournal(s) {
			journal++
		}
	}
	if journal != 5 || FromJournal(Edge) || FromJournal(FunctionEdge) || FromJournal(Realtime) {
		t.Errorf("journal streams: %d", journal)
	}
	if Collected("function_logs") || FromJournal("function_logs") {
		t.Error("function_logs counts as collected")
	}
	all[0] = "changed"
	if Streams()[0] != Edge {
		t.Error("Streams returns the package's own slice")
	}
}

func TestID(t *testing.T) {
	at := time.Date(2026, 12, 8, 11, 42, 17, 123456000, time.UTC)
	id := NewID(at, 0xdeadbeef)
	if len(id) != 32 || !strings.HasSuffix(id, "00000000deadbeef") {
		t.Fatalf("id %q", id)
	}
	if got, ok := IDTime(id); !ok || !got.Equal(at) {
		t.Fatalf("time of %q: %v, %v", id, got, ok)
	}
	if later := NewID(at.Add(time.Microsecond), 0); later <= id {
		t.Errorf("ids do not sort by time: %q, %q", id, later)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 32), strings.Repeat("f", 32), id + "0"} {
		if _, ok := IDTime(bad); ok {
			t.Errorf("IDTime accepted %q", bad)
		}
	}
}

func TestCut(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJyb2xlIjoic2VydmljZV9yb2xlIn0.c2lnbmF0dXJlc2lnbmF0dXJl"
	for _, c := range []struct {
		name, in string
		n        int
		want     string
	}{
		{"short", "abc", 3, "abc"},
		{"words", "one two three", 11, "one two …"},
		{"word broken", "one two three", 9, "one …"},
		{"nothing but a token", strings.Repeat("a", 100), 20, "…"},
		{"jwt", "token " + jwt, 40, "token …"},
		{"secret key", "key: sb_secret_abcdefghijklmnop", 20, "key: …"},
		{"encoded", "/x?a=1&apikey=ab%2Bcd%3D%3Def~g+h", 28, "/x?a=1&…"},
		{"separator kept", "?select=*&token=abcdefghij", 20, "?select=*&…"},
		{"rune not split", "éééééé", 8, "éé…"},
		{"no room for the mark", "abcdef", 2, ""},
		{"zero", "abcdef", 0, ""},
		{"negative", "abcdef", -1, ""},
		{"empty", "", 0, ""},
	} {
		got := Cut(c.in, c.n)
		if got != c.want {
			t.Errorf("%s: Cut(%q, %d) = %q, want %q", c.name, c.in, c.n, got, c.want)
		}
	}
}

// Wherever the cut falls, no piece of a token is left and the bound holds.
func TestCutLeavesNoTokenTail(t *testing.T) {
	const token = "sbp_0123456789abcdef.ABC-_~+/=%XYZ"
	in := `{"msg": "ünï ` + token + `" , "t":"` + token + `"}`
	for n := 0; n <= len(in)+1; n++ {
		got := Cut(in, n)
		if n >= len(in) {
			if got != in {
				t.Fatalf("n=%d changed a string that fits: %q", n, got)
			}
			continue
		}
		if len(got) > max(n, 0) || !utf8.ValidString(got) {
			t.Fatalf("n=%d: %d bytes, %q", n, len(got), got)
		}
		if got == "" {
			continue
		}
		kept, ok := strings.CutSuffix(got, "…")
		if !ok || !strings.HasPrefix(in, kept) {
			t.Fatalf("n=%d: %q", n, got)
		}
		if kept != "" && tokenByte(kept[len(kept)-1]) {
			t.Fatalf("n=%d ends in a token character: %q", n, got)
		}
		if i := strings.LastIndex(kept, "sbp_"); i >= 0 && !strings.Contains(kept[i:], token) {
			t.Fatalf("n=%d left a piece of the token: %q", n, got)
		}
	}
}

func TestHydrate(t *testing.T) {
	edge := func() *Record {
		return &Record{Stream: Edge, Attrs: map[string]string{
			"request.method": "GET", "request.path": "/rest/v1/todos", "request.search": "?select=*",
			"request.host": "abc.api.example.com", "response.status_code": "200", "response.origin_time": "12",
		}}
	}
	r := edge()
	Hydrate(r)
	Hydrate(r) // again changes nothing
	if want := "GET 200 /rest/v1/todos?select=* 12ms"; r.Message != want {
		t.Errorf("message %q, want %q", r.Message, want)
	}
	if want := "https://abc.api.example.com/rest/v1/todos?select=*"; r.Attrs["request.url"] != want {
		t.Errorf("url %q, want %q", r.Attrs["request.url"], want)
	}

	r = edge()
	r.Attrs["request.search"] = "select=*" // without the "?"
	delete(r.Attrs, "response.origin_time")
	delete(r.Attrs, "request.host")
	Hydrate(r)
	if r.Message != "GET 200 /rest/v1/todos?select=*" || r.Attrs["request.url"] != "" {
		t.Errorf("without duration and host: %q, %q", r.Message, r.Attrs["request.url"])
	}

	notice := &Record{Stream: Edge, Message: "supavise: dropped 3 log records (rate limit)", Attrs: map[string]string{"identifier": "x"}}
	Hydrate(notice)
	if len(notice.Attrs) != 1 || notice.Message != "supavise: dropped 3 log records (rate limit)" {
		t.Errorf("notice: %+v", notice)
	}
	other := edge()
	other.Stream = Realtime
	Hydrate(other)
	if other.Message != "" || other.Attrs["request.url"] != "" {
		t.Errorf("another stream: %+v", other)
	}
	Hydrate(&Record{Stream: Edge}) // no attributes
}
