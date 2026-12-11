package e2e

// This file has no build tag, so `go test ./...` (and CI's Test job) checks
// the feature list even when the e2e suite itself is not run.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

type feature struct {
	ID          string   `json:"id"`
	Category    string   `json:"category"`
	Description string   `json:"description"`
	Steps       []string `json:"steps"`
	Passes      *bool    `json:"passes"`
	VerifiedBy  []string `json:"verified_by"`
	Notes       string   `json:"notes"`
}

// TestFeatureList checks docs/agent/features.json: every feature is well
// formed, and every feature marked as passing names e2e tests that exist.
func TestFeatureList(t *testing.T) {
	raw, err := os.ReadFile("../docs/agent/features.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		About    string    `json:"about"`
		Features []feature `json:"features"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("features.json: %v", err)
	}
	if len(doc.Features) == 0 {
		t.Fatal("features.json lists no features")
	}

	tests := e2eTestNames(t)
	seen := map[string]bool{}
	for i, f := range doc.Features {
		where := f.ID
		if where == "" {
			where = fmt.Sprintf("feature #%d", i)
		}
		switch {
		case f.ID == "":
			t.Errorf("%s: missing id", where)
		case seen[f.ID]:
			t.Errorf("%s: duplicate id", where)
		}
		seen[f.ID] = true
		if f.Category == "" || f.Description == "" || len(f.Steps) == 0 {
			t.Errorf("%s: needs category, description and steps", where)
		}
		if f.Passes == nil {
			t.Errorf("%s: missing passes", where)
			continue
		}
		if *f.Passes && len(f.VerifiedBy) == 0 {
			t.Errorf("%s: passes is true but verified_by names no e2e test", where)
		}
		for _, name := range f.VerifiedBy {
			if !tests[name] {
				t.Errorf("%s: verified_by %q is not a test in e2e/", where, name)
			}
		}
	}
}

var testFuncRE = regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)

func e2eTestNames(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range testFuncRE.FindAllSubmatch(b, -1) {
			names[string(m[1])] = true
		}
	}
	return names
}
