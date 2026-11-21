// Package archtest enforces the dependency rule from docs/architecture.md.
// It turns the most important architectural review comment into a failing
// test, so neither a human nor an agent reviewer has to catch it by eye.
package archtest

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "rm2video/"

// allowed maps a layer to the internal layers it may import.
// Anything not listed is forbidden. Test files are exempt.
var allowed = map[string][]string{
	"contracts":         {}, // embedded JSON Schemas, a leaf (docs/adr/0008)
	"internal/domain":   {},
	"internal/ports":    {"internal/domain"},
	"internal/app":      {"internal/domain", "internal/ports"},
	"internal/ingest":   {"internal/domain"},
	"internal/adapters": {"internal/domain", "internal/ports", "contracts"},
	"cmd":               {"internal/"}, // composition root may wire everything
}

func layerOf(rel string) string {
	for layer := range allowed {
		if rel == layer || strings.HasPrefix(rel, layer+"/") {
			return layer
		}
	}
	return ""
}

func TestDependencyRule(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relFile, _ := filepath.Rel(root, path)
		rel := filepath.ToSlash(filepath.Dir(relFile))
		layer := layerOf(rel)
		if layer == "" {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if !strings.HasPrefix(p, module) {
				continue
			}
			target := strings.TrimPrefix(p, module)
			if layerOf(target) == layer {
				continue // same layer, e.g. adapters/fake -> adapters/x is allowed
			}
			ok := false
			for _, a := range allowed[layer] {
				if target == a || strings.HasPrefix(target, a) {
					ok = true
					break
				}
			}
			if !ok {
				t.Errorf("%s: layer %q must not import %q (see docs/architecture.md)", relFile, layer, target)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no files checked: archtest is misconfigured")
	}
}
