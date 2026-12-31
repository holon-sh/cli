package appcheck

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
	own                                goSource
	sources                            []goSource // with its tests, once [loadGoModule] has read them
}

// goSource holds files that are checked together, and what the type checker says about them.
type goSource struct {
	files []*ast.File
	info  *types.Info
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
		p.types, p.own = m.check(p, p.GoFiles)
	}
	return p.types, nil
}

func (m goModule) check(p *goPackage, names []string) (*types.Package, goSource) {
	var files []*ast.File
	for _, name := range names {
		if file, _ := parser.ParseFile(m.FileSet, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution); file != nil {
			files = append(files, file)
		}
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	config := types.Config{Importer: m, Error: func(error) {}}
	checked, _ := config.Check(p.ImportPath, m.FileSet, files, info)
	return checked, goSource{files, info}
}

// client reports whether p is a generated client.
func (p *goPackage) client() bool {
	return filepath.Dir(p.Dir) == filepath.Join(p.Module.Dir, GoClients)
}

// all returns the packages in the order of their paths.
func (m goModule) all() []*goPackage {
	return slices.SortedFunc(maps.Values(m.packages), func(a, b *goPackage) int { return cmp.Compare(a.ImportPath, b.ImportPath) })
}

// at returns where pos is, from the root of p's module.
func (m goModule) at(p *goPackage, pos token.Pos) string {
	at := m.Position(pos)
	at.Filename, _ = filepath.Rel(p.Module.Dir, at.Filename)
	return at.String()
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

func loadGoModule(ctx context.Context, dir, program string, env []string, stderr io.Writer) (module goModule, err error) {
	var list bytes.Buffer
	if err := commandenv.RunStreaming(ctx, dir, program, []string{"list", "-json=Dir,ImportPath,GoFiles,TestGoFiles,XTestGoFiles,Module", "./..."}, env, &list, stderr); err != nil {
		return module, err
	}
	module = goModule{token.NewFileSet(), map[string]*goPackage{}}
	for decoder := json.NewDecoder(&list); decoder.More(); {
		p := &goPackage{}
		if err := decoder.Decode(p); err != nil {
			return module, err
		}
		module.packages[p.ImportPath] = p
	}
	for _, p := range module.packages {
		_, _ = module.Import(p.ImportPath)
		own := p.own
		if len(p.TestGoFiles) > 0 {
			_, own = module.check(p, slices.Concat(p.GoFiles, p.TestGoFiles))
		}
		p.sources = []goSource{own}
		if len(p.XTestGoFiles) > 0 {
			_, tests := module.check(p, p.XTestGoFiles)
			p.sources = append(p.sources, tests)
		}
	}
	return module, nil
}

// checkArguments refuses Go code that leaves out an argument that the called app requires. The compiler accepts it, and the
// call would send a zero value, which that app cannot tell from one that the code gives.
func (m goModule) checkArguments(stdout io.Writer) error {
	inputs := map[types.Type]bool{}
	for path, p := range m.packages {
		if !p.client() {
			continue
		}
		client, _ := m.Import(path)
		if declared := client.Scope().Lookup("Client"); declared != nil {
			for method := range declared.Type().(*types.Named).Methods() {
				for parameter := range method.Signature().Params().Variables() {
					addTypes(inputs, parameter.Type())
				}
			}
		}
	}
	var refused error
	for _, p := range m.all() {
		for _, source := range p.sources {
			for _, file := range source.files {
				ast.Inspect(file, func(n ast.Node) bool {
					if literal, ok := n.(*ast.CompositeLit); ok {
						for _, field := range leftOut(literal, source.info.TypeOf(literal), inputs) {
							fmt.Fprintf(stdout, "%s: missing argument %s, which %s requires\n", m.at(p, literal.Pos()), field.Name(), field.Pkg().Name())
							refused = errors.New("missing arguments")
						}
					}
					return true
				})
			}
		}
	}
	return refused
}

// leftOut names the required fields that literal does not set, if inputs has its type t.
func leftOut(literal *ast.CompositeLit, t types.Type, inputs map[types.Type]bool) (fields []*types.Var) {
	input := structOf(t)
	if input == nil || !inputs[input] {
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
