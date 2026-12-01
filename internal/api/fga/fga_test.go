package fga

import (
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/versions"
	"gopkg.in/yaml.v3"
)

func TestRequirementsAreWellFormed(t *testing.T) {
	f := Load()
	if len(f.Requirements) < 200 {
		t.Fatalf("only %d keys: the generator lost entries", len(f.Requirements))
	}
	if n := len(f.IDs()); n != 81 {
		t.Errorf("%d permission ids, Studio's file at the pinned commit names 81", n)
	}
	for key, groups := range f.Requirements {
		method, path, ok := strings.Cut(key, " ")
		if !ok || !strings.HasPrefix(path, "/") || strings.ToUpper(method) != method {
			t.Errorf("key %q is not METHOD /path", key)
		}
		if len(groups) == 0 {
			t.Errorf("%s has no group: an unguarded endpoint is left out of the file", key)
		}
		for _, g := range groups {
			if len(g) == 0 {
				t.Errorf("%s has an empty group", key)
			}
		}
	}
	if f.License == "" || !strings.Contains(f.License, "Apache-2.0") {
		t.Errorf("license %q", f.License)
	}
}

// requirements.json is generated at the commit of the Studio build, so a Studio bump that forgets
// to run the generator fails here.
func TestRequirementsAreOfTheStudioInVersionsYAML(t *testing.T) {
	var v struct {
		Studio struct {
			Tag string `yaml:"tag"`
		} `yaml:"studio"`
	}
	if err := yaml.Unmarshal(versions.VersionsYAML, &v); err != nil {
		t.Fatal(err)
	}
	if err := Load().CheckStudioTag(v.Studio.Tag); err != nil {
		t.Fatal(err)
	}
}

func TestCheckStudioTag(t *testing.T) {
	f := &File{Commit: "2135b29416831c0c9bec554c86dd2d806577a085"}
	if err := f.CheckStudioTag("2026.11.30-sha-2135b29"); err != nil {
		t.Errorf("the commit of the tag: %v", err)
	}
	for _, tag := range []string{"2026.10.05-sha-94b8b06", "2026.11.30", "x-sha-2135b"} {
		if err := f.CheckStudioTag(tag); err == nil {
			t.Errorf("%q was accepted", tag)
		}
	}
	if err := (&File{Commit: "2135b29"}).CheckStudioTag("2026.11.30-sha-2135b29"); err == nil {
		t.Error("a short commit in the file was accepted")
	}
}
