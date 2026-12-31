package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/commandenv"
)

type goPackage struct {
	Dir, ImportPath                    string
	GoFiles, TestGoFiles, XTestGoFiles []string
	Module                             struct{ Dir string }
	types                              *types.Package
}

// goModule reads the packages of a module from their source.
type goModule struct {
	*token.FileSet
	packages map[string]*goPackage
}

// Import fails for a package of another module. The type checker then goes on without the types of what it declares.
func (m goModule) Import(path string) (*types.Package, error) {
	p := m.packages[path]
	if p == nil {
		return nil, errors.New("not in this module")
	}
	if p.types == nil {
		p.types = m.check(p, p.GoFiles, nil)
	}
	return p.types, nil
}

func (m goModule) check(p *goPackage, names []string, info *types.Info) *types.Package {
	var files []*ast.File
	for _, name := range names {
		if file, _ := parser.ParseFile(m.FileSet, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution); file != nil {
			files = append(files, file)
		}
	}
	config := types.Config{Importer: m, Error: func(error) {}}
	checked, _ := config.Check(p.ImportPath, m.FileSet, files, info)
	return checked
}

// addTypes adds t to found with every type that a value of it holds.
func addTypes(found map[types.Type]bool, t types.Type) {
	t = t.Underlying()
	if found[t] {
		return
	}
	found[t] = true
	switch t := t.(type) {
	case *types.Struct:
		for field := range t.Fields() {
			addTypes(found, field.Type())
		}
	case interface{ Elem() types.Type }:
		addTypes(found, t.Elem())
	}
}

// checkArguments refuses Go code that leaves out an argument that the called app requires. The compiler accepts it, and the
// call would send a zero value, which that app cannot tell from one that the code gives.
func checkArguments(ctx context.Context, dir, program string, env []string, stdout, stderr io.Writer) error {
	var list bytes.Buffer
	if err := commandenv.RunStreaming(ctx, dir, program, []string{"list", "-json=Dir,ImportPath,GoFiles,TestGoFiles,XTestGoFiles,Module", "./..."}, env, &list, stderr); err != nil {
		return err
	}
	module := goModule{token.NewFileSet(), map[string]*goPackage{}}
	for decoder := json.NewDecoder(&list); decoder.More(); {
		p := &goPackage{}
		if err := decoder.Decode(p); err != nil {
			return err
		}
		module.packages[p.ImportPath] = p
	}
	inputs := map[types.Type]bool{}
	for path, p := range module.packages {
		if filepath.Dir(p.Dir) != slotDirectory(p.Module.Dir, TargetGo) {
			continue
		}
		client, _ := module.Import(path)
		if declared := client.Scope().Lookup("Client"); declared != nil {
			for method := range declared.Type().(*types.Named).Methods() {
				for parameter := range method.Signature().Params().Variables() {
					addTypes(inputs, parameter.Type())
				}
			}
		}
	}
	var refused error
	for _, path := range slices.Sorted(maps.Keys(module.packages)) {
		p, info := module.packages[path], &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
		module.check(p, slices.Concat(p.GoFiles, p.TestGoFiles), info)
		module.check(p, p.XTestGoFiles, info)
		for _, expression := range slices.SortedFunc(maps.Keys(info.Types), func(a, b ast.Expr) int { return cmp.Compare(a.Pos(), b.Pos()) }) {
			literal, ok := expression.(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, field := range leftOut(literal, info.TypeOf(literal), inputs) {
				at := module.Position(literal.Pos())
				at.Filename, _ = filepath.Rel(p.Module.Dir, at.Filename)
				fmt.Fprintf(stdout, "%s: missing argument %s, which %s requires\n", at, field.Name(), field.Pkg().Name())
				refused = errors.New("missing arguments")
			}
		}
	}
	return refused
}

// leftOut names the required fields that literal does not set, if inputs has its type t.
func leftOut(literal *ast.CompositeLit, t types.Type, inputs map[types.Type]bool) (fields []*types.Var) {
	if pointer, ok := t.Underlying().(*types.Pointer); ok {
		t = pointer.Elem() // an element written as {…} in a list of pointers
	}
	input, ok := t.Underlying().(*types.Struct)
	if !ok || !inputs[input] {
		return nil
	}
	given := map[string]bool{}
	for _, element := range literal.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return nil // without names, the compiler wants every field
		}
		given[pair.Key.(*ast.Ident).Name] = true
	}
	for i := range input.NumFields() {
		field, tag := input.Field(i), reflect.StructTag(input.Tag(i)).Get("json")
		if tag != "" && !strings.Contains(tag, ",omit") && !given[field.Name()] {
			fields = append(fields, field)
		}
	}
	return fields
}
