package convert

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// buildFiles are the files the build is in. What is in none of them is either the
// comparison or the reader of the old files, which both use.
func isBuildFile(name string) bool {
	if strings.HasPrefix(name, "build") || strings.HasPrefix(name, "match") {
		return true
	}
	return slices.Contains([]string{"files.go", "loosefiles.go", "left.go", "sink.go", "samejson.go", "oldtranscripts.go"}, name)
}

type noImports struct{}

func (noImports) Import(string) (*types.Package, error) { return nil, errors.New("not needed here") }

// A mistake in a rule both sides use would be made twice and seen by neither, so the
// comparison may use nothing that is declared beside the build.
func TestTheComparisonSharesNothingWithTheBuild(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	check := types.Config{Importer: noImports{}, Error: func(error) {}} // only names of this package are asked for
	pkg, _ := check.Check("convert", fset, files, info)
	fileOf := func(at token.Pos) string { return filepath.Base(fset.Position(at).Filename) }
	seen := 0
	for id, used := range info.Uses {
		if used.Pkg() != pkg || !strings.HasPrefix(fileOf(id.Pos()), "compare") {
			continue
		}
		seen++
		if from := fileOf(used.Pos()); isBuildFile(from) {
			t.Errorf("%s uses %s of %s", fset.Position(id.Pos()), used.Name(), from)
		}
	}
	if seen < 1000 {
		t.Errorf("only %d names were looked at", seen)
	}
}
