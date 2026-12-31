package typegen

import (
	"encoding/json"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
)

// goAnnotations is the variable of a generated client that holds the annotations of its tools, as JSON.
const goAnnotations = "annotations"

// goReader reads the functions of a module. The SDK's packages have no types here, so it knows their methods by name.
type goReader struct {
	goModule
	found    []*function
	byID     map[string]*function
	declared map[*ast.CallExpr]*function
	values   map[string]goValue
}

// goValue is what a variable is declared with.
type goValue struct {
	ast.Expr
	info *types.Info
}

// functions returns the functions of the module, those that it declares on an app, and the tools of the apps it calls.
func (m goModule) functions() []*function {
	r := &goReader{goModule: m, byID: map[string]*function{}, declared: map[*ast.CallExpr]*function{}, values: map[string]goValue{}}
	// A declaration names functions of any package, and is changed by calls in any other.
	for _, read := range []func(*goPackage, goSource){r.read, r.declare, r.modify} {
		for _, p := range m.all() {
			for _, source := range p.sources {
				read(p, source)
			}
		}
	}
	return r.found
}

func (r *goReader) add(id, name string, hints *hints, uses []use) *function {
	f := &function{id, name, hints, uses}
	r.found, r.byID[id] = append(r.found, f), f
	return f
}

// id is the same each time that a package is checked.
func (r *goReader) id(pos token.Pos) string { return r.Position(pos).String() }

// uses returns what nodes name. In a.b that is b alone.
func (r *goReader) uses(p *goPackage, info *types.Info, nodes ...ast.Node) (uses []use) {
	skipped := map[ast.Node]bool{}
	for _, node := range nodes {
		ast.Inspect(node, func(n ast.Node) bool {
			name, ok := n.(*ast.Ident)
			if selector, selects := n.(*ast.SelectorExpr); selects {
				name, ok = selector.Sel, true
				skipped[selector.X], skipped[selector.Sel] = true, true
			}
			if used := info.Uses[name]; ok && !skipped[n] && used != nil {
				uses = append(uses, use{r.id(used.Pos()), r.at(p, name.Pos())})
			}
			return true
		})
	}
	return uses
}

func (r *goReader) read(p *goPackage, source goSource) {
	if p.client() {
		r.tools(source.files)
		return
	}
	define := func(names []ast.Expr, values []ast.Expr) {
		for i, name := range names {
			if name, ok := name.(*ast.Ident); ok && len(values) == len(names) && source.info.Defs[name] != nil {
				r.values[r.id(name.Pos())] = goValue{values[i], source.info}
			}
		}
	}
	for _, file := range source.files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Body != nil {
					r.add(r.id(decl.Name.Pos()), decl.Name.Name, nil, r.uses(p, source.info, decl.Body))
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					if spec, ok := spec.(*ast.ValueSpec); ok {
						for _, name := range spec.Names {
							r.add(r.id(name.Pos()), name.Name, nil, r.uses(p, source.info, spec))
						}
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				define(n.Lhs, n.Rhs)
			case *ast.ValueSpec:
				names := make([]ast.Expr, len(n.Names))
				for i, name := range n.Names {
					names[i] = name
				}
				define(names, n.Values)
			}
			return true
		})
	}
}

// tools adds the tools of a generated client. A tool has a method, and another with Start before its name.
func (r *goReader) tools(files []*ast.File) {
	alias, annotations, methods := "", map[string]*hints{}, map[string][]*ast.Ident{}
	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if tool := firstString(decl); decl.Recv != nil {
					methods[tool] = append(methods[tool], decl.Name)
				} else if decl.Name.Name == "Connect" {
					alias = tool
				}
			case *ast.GenDecl:
				if spec, ok := decl.Specs[0].(*ast.ValueSpec); ok && spec.Names[0].Name == goAnnotations {
					_ = json.Unmarshal([]byte(firstString(spec)), &annotations)
				}
			}
		}
	}
	for tool, names := range methods {
		plain := slices.MinFunc(names, func(a, b *ast.Ident) int { return len(a.Name) - len(b.Name) })
		for _, method := range names {
			if hints := annotations[tool]; hints != nil && (method == plain || method.Name == "Start"+plain.Name) {
				r.add(r.id(method.Pos()), alias+"."+tool, hints, nil)
			}
		}
	}
}

// method returns the name of the method that call calls, and what it is called on.
func method(call *ast.CallExpr) (name string, on ast.Expr) {
	fun := call.Fun
	switch generic := fun.(type) {
	case *ast.IndexExpr:
		fun = generic.X
	case *ast.IndexListExpr:
		fun = generic.X
	}
	if selector, ok := fun.(*ast.SelectorExpr); ok {
		return selector.Sel.Name, selector.X
	}
	return "", nil
}

func calls(source goSource, visit func(call *ast.CallExpr, name string, on ast.Expr)) {
	for _, file := range source.files {
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if name, on := method(call); on != nil {
					visit(call, name, on)
				}
			}
			return true
		})
	}
}

// isText reports whether expression is a string, or may be one because another module declares it.
func (s goSource) isText(expression ast.Expr) bool {
	basic, ok := s.info.TypeOf(expression).(*types.Basic)
	return ok && (basic.Info()&types.IsString != 0 || basic.Kind() == types.Invalid)
}

// text returns the string that expression always is.
func (s goSource) text(expression ast.Expr) string {
	if value := s.info.Types[expression].Value; value != nil && value.Kind() == constant.String {
		return constant.StringVal(value)
	}
	return types.ExprString(expression)
}

// declare adds what app.Fn.Read, app.Fn.Write and app.Event declare. Each takes a name and a description first, by which it
// knows them where app or app.Fn has another name.
func (r *goReader) declare(p *goPackage, source goSource) {
	if p.client() {
		return
	}
	calls(source, func(call *ast.CallExpr, name string, _ ast.Expr) {
		does := &hints{ReadOnlyHint: new(name != "Write"), DestructiveHint: new(name == "Write")}
		declared := func(handlers ...ast.Node) *function {
			return r.add(r.id(call.Pos())+name, source.text(call.Args[0]), does, r.uses(p, source.info, handlers...))
		}
		if len(call.Args) < 3 || !source.isText(call.Args[0]) || !source.isText(call.Args[1]) {
			return
		}
		switch {
		case name == "Event" && len(call.Args) == 4:
			declared(call.Args[2], call.Args[3])
		case (name == "Read" || name == "Write") && len(call.Args) == 3:
			handler := call.Args[2]
			r.declared[call] = declared(handler)
			if void, ok := handler.(*ast.CallExpr); ok {
				if name, _ := method(void); name == "Void" && len(void.Args) == 1 {
					handler = void.Args[0]
				}
			}
			// The app's own code calls the function itself, and not what declares it.
			switch handler.(type) {
			case *ast.Ident, *ast.SelectorExpr:
				for _, used := range r.uses(p, source.info, handler) {
					if own := r.byID[used.ID]; own != nil && own.Hints == nil {
						own.Name, own.Hints = r.declared[call].Name, does
					}
				}
			}
		}
	})
}

// declaration returns the function that expression declares, or whose declaration it goes on with.
func (r *goReader) declaration(info *types.Info, expression ast.Expr) *function {
	switch expression := expression.(type) {
	case *ast.CallExpr:
		if f := r.declared[expression]; f != nil {
			return f
		}
		name, on := method(expression)
		if name == "Task" && len(expression.Args) == 2 {
			on = expression.Args[0]
		}
		return r.declaration(info, on)
	case *ast.SelectorExpr:
		return r.declaration(info, expression.Sel)
	case *ast.Ident:
		if named := info.Uses[expression]; named != nil {
			value := r.values[r.id(named.Pos())]
			return r.declaration(value.info, value.Expr)
		}
	}
	return nil
}

// modify adds what the methods of a declared function and of a task say.
func (r *goReader) modify(p *goPackage, source goSource) {
	if p.client() {
		return
	}
	calls(source, func(call *ast.CallExpr, name string, on ast.Expr) {
		var does *hints
		f := r.declaration(source.info, on)
		switch {
		case f == nil:
			return
		case name == "NonDestructive":
			f.Hints.DestructiveHint = new(false)
			return
		case name == "Update" || name == "Cancel":
			does = f.Hints
		case name == "Confirm" || name == "Result":
			does = &hints{ReadOnlyHint: new(true)}
		default:
			return
		}
		called := f.Name + "'s confirm"
		if name != "Confirm" {
			called = source.text(call.Args[0])
		}
		r.add(r.id(call.Pos())+name, called, does, r.uses(p, source.info, call.Args[len(call.Args)-1]))
	})
}
