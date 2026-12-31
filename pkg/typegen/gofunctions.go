package typegen

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"strings"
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
	byTool   map[string][]string // the IDs of the tools of generated clients, by name
}

// goValue is what a variable is declared with.
type goValue struct {
	ast.Expr
	info *types.Info
}

// functions returns the functions of the module, those that it declares on an app, and the tools of the apps it calls.
func (m goModule) functions() []*function {
	r := &goReader{goModule: m, byID: map[string]*function{}, declared: map[*ast.CallExpr]*function{}, values: map[string]goValue{}, byTool: map[string][]string{}}
	// A declaration names functions of any package, and is changed by calls in any other.
	for _, read := range []func(*goPackage, goSource){r.tools, r.read, r.declare, r.modify} {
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

// uses returns what nodes name. In a.b that is b alone.
func (r *goReader) uses(p *goPackage, info *types.Info, nodes ...ast.Node) (uses []use) {
	r.named(info, nodes, func(name *ast.Ident, used types.Object) {
		uses = append(uses, use{r.id(used.Pos()), r.at(p, name.Pos())})
	})
	for _, node := range nodes {
		uses = append(uses, r.namedTools(p, info, node)...)
	}
	return uses
}

// namedTools returns the tools that node calls by their names, such as in a string.
func (r *goReader) namedTools(p *goPackage, info *types.Info, node ast.Node) (uses []use) {
	ast.Inspect(node, func(n ast.Node) bool {
		if literal, ok := n.(*ast.CompositeLit); ok && literal.Type != nil && toolCall.MatchString(types.ExprString(literal.Type)) {
			for _, tool := range r.calledTools(info, literal) {
				uses = append(uses, use{tool, r.at(p, literal.Pos())})
			}
		}
		return true
	})
	return uses
}

// toolCall matches the types that call a tool by its name.
var toolCall = regexp.MustCompile(`\b(CallToolParams(Raw)?|Remote\[.*\])$`)

// calledTools returns the tools that call may name: every one, where only the running app knows the name.
func (r *goReader) calledTools(info *types.Info, call *ast.CompositeLit) (tools []string) {
	for _, element := range call.Elts {
		if keyed, ok := element.(*ast.KeyValueExpr); ok && types.ExprString(keyed.Key) == "Name" {
			name := info.Types[keyed.Value].Value
			for _, tool := range slices.Sorted(maps.Keys(r.byTool)) {
				if name == nil || name.Kind() == constant.String && constant.StringVal(name) == tool {
					tools = append(tools, r.byTool[tool]...)
				}
			}
		}
	}
	return tools
}

func (r *goReader) named(info *types.Info, nodes []ast.Node, visit func(*ast.Ident, types.Object)) {
	skipped := map[ast.Node]bool{}
	for _, node := range nodes {
		ast.Inspect(node, func(n ast.Node) bool {
			name, ok := n.(*ast.Ident)
			if selector, selects := n.(*ast.SelectorExpr); selects {
				name, ok = selector.Sel, true
				skipped[selector.X], skipped[selector.Sel] = true, true
			}
			if used := info.Uses[name]; ok && !skipped[n] && used != nil && used.Pos().IsValid() {
				visit(name, used)
			}
			return true
		})
	}
}

// kept returns what value may be or hold. That is not what it calls, which has run, but what that returns. What a call
// takes, only a library's function may give back unseen.
func (r *goReader) kept(p *goPackage, info *types.Info, value ast.Node) (uses []use) {
	called, taken := map[*ast.Ident]bool{}, []ast.Node{}
	ast.Inspect(value, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			name := callee(call)
			called[name] = true
			if known := info.Uses[name]; known != nil && known.Pos().IsValid() {
				for _, argument := range call.Args {
					taken = append(taken, argument)
				}
			}
		}
		_, runsLater := n.(*ast.FuncLit)
		return !runsLater
	})
	in := func(node ast.Node, pos token.Pos) bool { return node.Pos() <= pos && pos < node.End() }
	r.named(info, []ast.Node{value}, func(name *ast.Ident, used types.Object) {
		// What the value declares itself, such as a parameter of a function literal, is none of it.
		if in(value, used.Pos()) || slices.ContainsFunc(taken, func(argument ast.Node) bool { return in(argument, name.Pos()) }) {
			return
		}
		id := r.variable(used)
		if _, isType := used.(*types.TypeName); called[name] && !isType {
			id = "result " + id
		}
		uses = append(uses, use{id, r.at(p, name.Pos())})
	})
	return append(uses, r.namedTools(p, info, value)...)
}

// callee returns the name of what call calls, or nil if that has none.
func callee(call *ast.CallExpr) *ast.Ident {
	fun := call.Fun
	switch generic := fun.(type) {
	case *ast.IndexExpr:
		fun = generic.X
	case *ast.IndexListExpr:
		fun = generic.X
	}
	if selector, ok := fun.(*ast.SelectorExpr); ok {
		return selector.Sel
	}
	name, _ := fun.(*ast.Ident)
	return name
}

// variable returns the ID of what holds a value. A variable of a function has its own, which only other values name: the
// function itself is followed by what it names.
func (r *goReader) variable(object types.Object) string {
	if v, ok := object.(*types.Var); ok && !v.IsField() && v.Kind() != types.PackageVar {
		return "held:" + r.id(object.Pos())
	}
	return r.id(object.Pos())
}

// holds returns what node, of the function or variable with the ID, keeps in variables, parameters and fields, and returns.
func (r *goReader) holds(p *goPackage, info *types.Info, id string, node ast.Node) (holds []hold) {
	put := func(in string, value ast.Node) {
		for _, held := range r.kept(p, info, value) {
			holds = append(holds, hold{in, held})
		}
	}
	keep := func(in types.Object, value ast.Node) {
		if in != nil {
			put(r.variable(in), value)
		}
	}
	assign := func(targets, values []ast.Expr) {
		for i, target := range targets {
			if index, ok := target.(*ast.IndexExpr); ok {
				target = index.X
			}
			if selector, ok := target.(*ast.SelectorExpr); ok {
				target = selector.Sel
			}
			if name, ok := target.(*ast.Ident); ok && len(values) > 0 {
				keep(info.ObjectOf(name), values[min(i, len(values)-1)])
			}
		}
	}
	inner := map[ast.Node]bool{} // what the function literals in node return
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			assign(n.Lhs, n.Rhs)
		case *ast.SendStmt:
			assign([]ast.Expr{n.Chan}, []ast.Expr{n.Value})
		case *ast.FuncLit:
			ast.Inspect(n.Body, func(n ast.Node) bool {
				if returned, ok := n.(*ast.ReturnStmt); ok {
					inner[returned] = true
				}
				return true
			})
		case *ast.ReturnStmt:
			for _, result := range n.Results {
				if !inner[n] {
					put("result "+id, result)
				}
			}
		case *ast.RangeStmt:
			assign([]ast.Expr{n.Value}, []ast.Expr{n.X})
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if len(n.Values) > 0 && n != node { // which a variable of the package has as its uses
					keep(info.Defs[name], n.Values[min(i, len(n.Values)-1)])
				}
			}
		case *ast.CompositeLit:
			var fields *types.Struct
			if t := info.TypeOf(n); t != nil {
				fields, _ = t.Underlying().(*types.Struct)
			}
			for i, element := range n.Elts {
				if keyed, ok := element.(*ast.KeyValueExpr); ok && fields != nil {
					assign([]ast.Expr{keyed.Key}, []ast.Expr{keyed.Value})
				} else if fields != nil && i < fields.NumFields() {
					keep(fields.Field(i), element)
				}
			}
		case *ast.CallExpr:
			if signature, ok := info.TypeOf(n.Fun).(*types.Signature); ok && signature.Params().Len() > 0 {
				for i, argument := range n.Args {
					keep(signature.Params().At(min(i, signature.Params().Len()-1)), argument)
				}
			}
		}
		return true
	})
	return holds
}

func (r *goReader) read(p *goPackage, source goSource) {
	if p.client() {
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
					r.add(r.id(decl.Name.Pos()), decl.Name.Name, nil, r.uses(p, source.info, decl.Body)).Holds = r.holds(p, source.info, r.id(decl.Name.Pos()), decl.Body)
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range spec.Names {
							var held []use
							for _, value := range spec.Values {
								held = append(held, r.kept(p, source.info, value)...)
							}
							r.add(r.id(name.Pos()), name.Name, nil, held)
						}
						start := r.id(spec.Pos()) + " as the app starts"
						r.add(start, "", nil, r.uses(p, source.info, spec)).Holds = r.holds(p, source.info, start, spec)
					case *ast.TypeSpec:
						r.declareType(p, source.info, spec)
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

func (r *goReader) declareType(p *goPackage, info *types.Info, spec *ast.TypeSpec) {
	if info.Defs[spec.Name] == nil {
		return
	}
	declared := r.add(r.id(spec.Name.Pos()), spec.Name.Name, nil, r.uses(p, info, spec.Type))
	named := info.Defs[spec.Name].Type()
	declared.Abstract, declared.Members = types.IsInterface(named), map[string]string{}
	if !declared.Abstract {
		named = types.NewPointer(named)
	}
	for method := range types.NewMethodSet(named).Methods() {
		signature := method.Type().(*types.Signature)
		key := fmt.Sprint(method.Obj().Name(), signature.Params().Len(), signature.Results().Len())
		declared.Members[key] = r.id(method.Obj().Pos())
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
				r.byTool[tool] = append(r.byTool[tool], r.add(r.id(method.Pos()), alias+"."+tool, hints, nil).ID)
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
			for _, handler := range handlers { // which a variable may hold, or another function make
				uses = append(uses, r.kept(p, source.info, handler)...)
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
			if name := callee(&ast.CallExpr{Fun: handler}); name != nil {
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
		r.add(r.id(call.Pos())+name, called, does, r.kept(p, source.info, call.Args[len(call.Args)-1]))
	})
}
