package logs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLayout(t *testing.T) {
	for got, want := range map[string]string{
		StoreDir("/s"):    "/s/logstore",
		GatewayDir("/s"):  "/s/logstore/gateway",
		JournalDir("/s"):  "/s/logstore/journal",
		ControlDir("/s"):  "/s/logstore/control",
		ControlPath("/s"): "/s/logstore/control/control.json",
		StatusPath("/s"):  "/s/logstore/journal/status.json",
		CursorPath("/s"):  "/s/logstore/journal/cursor.json",
	} {
		if got != filepath.FromSlash(want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

func TestControlAndStatusRoundTrip(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 8, 11, 0, 0, 5000, time.UTC)
	cp, sp := filepath.Join(dir, "control.json"), filepath.Join(dir, "status.json")
	if _, err := ReadControl(cp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing control: %v", err)
	}
	if _, err := ReadStatus(sp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing status: %v", err)
	}
	c := Control{
		Generated: at, Enabled: true, NodeID: "n1", Refs: []string{"abcdefghijklmnopqrst"},
		Identifiers:      map[string]string{"abcdefghijklmnopqrst": "abcdefghijklmnopqrst-rr-eu-west-1-abcdef"},
		RetentionSeconds: 600, MaxProjectBytes: 1 << 20, MaxTotalBytes: 1 << 30, PoolerJSON: true,
		PoolerJSONSince: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
	}
	if err := WriteControl(cp, c); err != nil {
		t.Fatal(err)
	}
	c.V = FileVersion
	if got, err := ReadControl(cp); err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("control: %+v, %v", got, err)
	}
	s := Status{Updated: at, Following: false, Reason: "journalctl keeps exiting", Dropped: 3, Rejected: 4}
	if err := WriteStatus(sp, s); err != nil {
		t.Fatal(err)
	}
	s.V = FileVersion
	if got, err := ReadStatus(sp); err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("status: %+v, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{cp, sp} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o640 {
				t.Errorf("%s: %v, %v", p, fi.Mode(), err)
			}
		}
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 2 {
		t.Errorf("temporary files left behind: %v, %v", ents, err)
	}
}

func TestControlAndStatusRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.json")
	for name, body := range map[string]string{
		"another version": `{"v":2,"enabled":true}`,
		"no version":      `{}`,
		"torn":            `{"v":1,"enabled":tr`,
		"too large":       `{"v":1,"reason":"` + strings.Repeat("a", maxContractFile) + `"}`,
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, err := ReadControl(p); err == nil || c.Enabled {
			t.Errorf("%s: control accepted: %+v", name, c)
		}
		if _, err := ReadStatus(p); err == nil {
			t.Errorf("%s: status accepted", name)
		}
	}
}

// A reader that runs while the file is replaced sees one whole version or another.
func TestControlIsReplacedWhole(t *testing.T) {
	p := filepath.Join(t.TempDir(), "control.json")
	refs := make([]string, 500)
	for i := range refs {
		refs[i] = "abcdefghijklmnopqrst"
	}
	if err := WriteControl(p, Control{Refs: refs}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 200 {
			if err := WriteControl(p, Control{Refs: refs[:100+i]}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 200 {
		if c, err := ReadControl(p); err != nil || len(c.Refs) < 100 {
			t.Errorf("torn read: %d refs, %v", len(c.Refs), err)
			break
		}
	}
	wg.Wait()
}
