package appcheck

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const (
	// GoClients is the directory of a module that holds its generated clients.
	GoClients = "holon"
	// GoAnnotations is the variable of a generated client that holds the annotations of its tools, as JSON.
	GoAnnotations = "annotations"
)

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
	for _, read := range []func(*goPackage, goSource){r.types, r.tools, r.read, r.declare, r.modify} {
		for _, p := range m.all() {
			for _, source := range p.sources {
				source.files = slices.DeleteFunc(slices.Clone(source.files), func(file *ast.File) bool {
					return strings.HasSuffix(m.Position(file.Pos()).Filename, "_test.go")
				})
				read(p, source)
			}
		}
	}
	return r.found
}

func (r *goReader) add(id, name string, hints *hints, uses []use) *function {
	f := &function{ID: id, Name: name, Hints: hints, Uses: uses}
	r.found, r.byID[id] = append(r.found, f), f
	return f
}

// id is the same each time that a package is checked.
func (r *goReader) id(pos token.Pos) string { return r.Position(pos).String() }

// types adds the types that have methods. How much a method takes and returns is part of its name here. The types of that are
// not, because each package that is checked has its own of the same type.
func (r *goReader) types(_ *goPackage, source goSource) {
	for _, file := range source.files {
		ast.Inspect(file, func(n ast.Node) bool {
			var t types.Type
			switch n := n.(type) {
			case *ast.InterfaceType:
				t = source.info.TypeOf(n)
			case *ast.TypeSpec:
				if declared := source.info.Defs[n.Name]; declared != nil {
					t = types.NewPointer(declared.Type())
				}
			}
			if t == nil { // also in code around a library, which has no types here
				return true
			}
			found := r.add("type "+r.id(n.Pos()), "", nil, nil)
			found.Members = map[string]string{}
			for method := range types.NewMethodSet(t).Methods() {
				signature := method.Type().(*types.Signature)
				name := fmt.Sprintf("%s;%d;%d", method.Obj().Name(), signature.Params().Len(), signature.Results().Len())
				found.Members[name] = r.id(method.Obj().Pos())
			}
			if _, ok := n.(*ast.InterfaceType); ok {
				found.Requires = slices.Collect(maps.Keys(found.Members))
			}
			return true
		})
	}
}

// named returns the use of name, or nothing if that is of a library.
func (r *goReader) named(p *goPackage, info *types.Info, name *ast.Ident) []use {
	used := info.Uses[name]
	if used == nil || !used.Pos().IsValid() {
		return nil
	}
	return []use{{ID: r.id(used.Pos()), At: r.at(p, name.Pos())}}
}

// names returns what node names. As the value of a variable, it leaves out what a call returns that may fail: that has run.
func (r *goReader) names(p *goPackage, info *types.Info, node ast.Node, asValue bool) (uses []use) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr:
			ran, named := r.place(p, info, n.(ast.Expr), asValue)
			uses = slices.Concat(uses, ran, named)
			return false
		case *ast.FuncLit:
			uses = append(uses, r.names(p, info, n.Body, false)...)
			return false
		case *ast.CallExpr:
			return !asValue || !mayFail(info.TypeOf(n))
		case *ast.AssignStmt: // which does not use what the variable had before
			for _, target := range n.Lhs {
				ran, _ := r.place(p, info, target, asValue)
				uses = append(uses, ran...)
			}
			for _, value := range n.Rhs {
				uses = append(uses, r.names(p, info, value, asValue)...)
			}
			return false
		case *ast.KeyValueExpr:
			if field, ok := n.Key.(*ast.Ident); ok && isField(info.Uses[field]) {
				uses = append(uses, r.names(p, info, n.Value, asValue)...)
				return false
			}
		}
		return true
	})
	return uses
}

// place returns what expression names, if it is a variable, a field, or an element of one, and what runs to get there.
func (r *goReader) place(p *goPackage, info *types.Info, expression ast.Expr, asValue bool) (ran, named []use) {
	switch e := expression.(type) {
	case *ast.Ident:
		named = r.named(p, info, e)
	case *ast.SelectorExpr:
		ran, named = r.place(p, info, e.X, asValue)
		if member := r.named(p, info, e.Sel); member != nil {
			member[0].Of, named = named, member
		}
	case *ast.IndexExpr:
		ran, named = r.place(p, info, e.X, asValue)
		ran = append(ran, r.names(p, info, e.Index, asValue)...)
	case *ast.ParenExpr:
		return r.place(p, info, e.X, asValue)
	case *ast.StarExpr:
		return r.place(p, info, e.X, asValue)
	default:
		ran = r.names(p, info, e, asValue)
	}
	return ran, named
}

// mayFail reports whether t, which a call returns, is or ends with an error.
func mayFail(t types.Type) bool {
	if results, ok := t.(*types.Tuple); ok && results.Len() > 0 {
		t = results.At(results.Len() - 1).Type()
	}
	return t != nil && types.Identical(t, types.Universe.Lookup("error").Type())
}

// structOf returns the struct that a literal of type t makes, or nil if it makes none.
func structOf(t types.Type) *types.Struct {
	if t == nil {
		return nil
	}
	if pointer, ok := t.Underlying().(*types.Pointer); ok {
		t = pointer.Elem() // an element written as {…} in a list of pointers
	}
	made, _ := t.Underlying().(*types.Struct)
	return made
}

// elements returns the variables of a loop that get what is in the thing that it goes through, and not only a key or an index.
func elements(info *types.Info, loop *ast.RangeStmt) []ast.Expr {
	variables := []ast.Expr{loop.Key, loop.Value}
	var through types.Type
	if t := info.TypeOf(loop.X); t != nil {
		through = t.Underlying()
	}
	switch through.(type) {
	case *types.Chan, *types.Signature:
	case *types.Map, *types.Slice, *types.Array, *types.Pointer:
		variables = variables[1:]
	default: // an iterator of a library, which has no types here
		if loop.Value != nil {
			variables = variables[1:]
		}
	}
	return slices.DeleteFunc(variables, func(variable ast.Expr) bool {
		t := info.TypeOf(variable)
		if t == nil {
			return true
		}
		plain, ok := t.Underlying().(*types.Basic)
		return ok && plain.Kind() != types.Invalid
	})
}

func isField(object types.Object) bool {
	v, ok := object.(*types.Var)
	return ok && v.IsField()
}

// read adds the functions, the variables and the fields of the app.
func (r *goReader) read(p *goPackage, source goSource) {
	if p.client() {
		return
	}
	info := source.info
	keep := func(assigned types.Object, value ast.Expr) {
		if assigned == nil || !assigned.Pos().IsValid() {
			return
		}
		id := r.id(assigned.Pos())
		variable := r.byID[id]
		if variable == nil {
			variable = r.add(id, assigned.Name(), nil, nil)
		}
		variable.Uses = append(variable.Uses, r.names(p, info, value, true)...)
	}
	assign := func(target, value ast.Expr) {
		for element, ok := target.(*ast.IndexExpr); ok; element, ok = target.(*ast.IndexExpr) {
			target = element.X
		}
		if selector, ok := target.(*ast.SelectorExpr); ok {
			target = selector.Sel
		}
		if name, ok := target.(*ast.Ident); ok {
			if defined := info.Defs[name]; defined != nil {
				r.values[r.id(defined.Pos())] = goValue{value, info}
			}
			keep(info.ObjectOf(name), value)
		}
	}
	for _, file := range source.files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil {
					r.add(r.id(n.Name.Pos()), n.Name.Name, nil, r.names(p, info, n.Body, false))
				}
			case *ast.AssignStmt:
				for i, target := range n.Lhs {
					assign(target, n.Rhs[min(i, len(n.Rhs)-1)])
				}
			case *ast.ValueSpec:
				for i, name := range n.Names {
					if len(n.Values) > 0 {
						assign(name, n.Values[min(i, len(n.Values)-1)])
					}
				}
			case *ast.RangeStmt:
				for _, element := range elements(info, n) {
					assign(element, n.X)
				}
			case *ast.SendStmt:
				assign(n.Chan, n.Value)
			case *ast.CompositeLit:
				fields := structOf(info.TypeOf(n))
				for i, element := range n.Elts {
					if keyed, ok := element.(*ast.KeyValueExpr); ok && fields != nil {
						assign(keyed.Key, keyed.Value)
					} else if fields != nil && i < fields.NumFields() {
						keep(fields.Field(i), element)
					}
				}
			}
			return true
		})
	}
}

// tools adds the tools of a generated client. A tool has a method, and another with Start before its name.
func (r *goReader) tools(p *goPackage, source goSource) {
	if !p.client() {
		return
	}
	alias, annotations, methods := "", map[string]*hints{}, map[string][]*ast.Ident{}
	for _, file := range source.files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if tool := FirstString(decl); decl.Recv != nil {
					methods[tool] = append(methods[tool], decl.Name)
				} else if decl.Name.Name == "Connect" {
					alias = tool
				}
			case *ast.GenDecl:
				if spec, ok := decl.Specs[0].(*ast.ValueSpec); ok && spec.Names[0].Name == GoAnnotations {
					_ = json.Unmarshal([]byte(FirstString(spec)), &annotations)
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
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok && source.info.Uses[selector.Sel] != nil {
			return // a method of the app's own
		}
		does := &hints{ReadOnlyHint: new(name != "Write"), DestructiveHint: new(name == "Write")}
		declared := func(handlers ...ast.Node) *function {
			var uses []use
			for _, handler := range handlers {
				uses = append(uses, r.names(p, source.info, handler, false)...)
			}
			return r.add(r.id(call.Pos())+name, source.text(call.Args[0]), does, uses)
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
			if selector, ok := handler.(*ast.SelectorExpr); ok {
				handler = selector.Sel
			}
			if name, ok := handler.(*ast.Ident); ok {
				if function, ok := source.info.Uses[name].(*types.Func); ok {
					if own := r.byID[r.id(function.Pos())]; own != nil && own.Hints == nil {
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
		r.add(r.id(call.Pos())+name, called, does, r.names(p, source.info, call.Args[len(call.Args)-1], false))
	})
}

// FirstString returns the first string literal in node. In flong's client it names the tool of a method or of an entry in
// Tools.
func FirstString(node ast.Node) (text string) {
	ast.Inspect(node, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && text == "" {
			text, _ = strconv.Unquote(lit.Value)
		}
		return text == ""
	})
	return text
}
