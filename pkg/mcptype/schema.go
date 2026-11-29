package mcptype

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// shape is one schema's type with the named types from its definitions and $defs sections, and
// the types to declare with it: as parsed, the recursive types it mentions; once shared, every type
// rendered by name that its binding uses first here.
type shape struct {
	value    typ
	named    map[string]typ
	declared []*declaration
}

// nameDeclarations names each declaration of a binding's tools after its contents, so that a name
// never depends on which tools share it. Inputs and outputs are named apart, each as the binding's
// name, Input or Output, and the declaration's label. Declarations with one label take it in the
// order of their keys, the second and later ones with a number.
func nameDeclarations(names map[string]bool, binding string, tools catalog) {
	for _, direction := range []string{"Input", "Output"} {
		var refs []*declaration
		for _, name := range sortedKeys(tools) {
			declared := tools[name].input
			if direction == "Output" {
				declared = tools[name].output
			}
			refs = append(refs, declared.declared...)
		}
		slices.SortFunc(refs, func(a, b *declaration) int { return cmp.Or(cmp.Compare(a.label, b.label), cmp.Compare(a.key, b.key)) })
		for _, ref := range refs {
			ref.name = unique(names, typeIdentifier(binding)+direction+typeIdentifier(ref.label))
		}
	}
}

// declaration is a type rendered by name: one that refers to itself, which only a declared name can
// express, a type that a definition or title names, or an object that several places in a binding's
// inputs or outputs share.
type declaration struct {
	value  typ
	cyclic bool
	// definition is the name of the definition or title it is declared from, if any.
	definition string
	// Once shared, label names the type by its contents within its binding's inputs or outputs, and
	// key spells them.
	label, key string
	name       string // Assigned by nameDeclarations.
}

type typeKind uint8

const (
	kindUnknown typeKind = iota
	kindNever
	kindString
	kindInteger
	kindNumber
	kindBoolean
	kindNull
	kindLiteral
	kindArray
	kindTuple
	kindObject
	kindUnion
	kindIntersection
	kindDeclared
	kindFile
)

// typ is the type a schema describes.
type typ struct {
	kind       typeKind
	literal    Value            // kindLiteral
	min        int              // kindTuple: required prefix length
	fields     map[string]field // kindObject
	definition string           // The definition or title that names it, until shared
	extra      extra            // kindTuple rest, kindObject additional properties
	items      []typ            // kindArray item, kindTuple prefix, kindUnion, kindIntersection
	ref        *declaration     // kindDeclared
}

type extraKind uint8

// extraKind is what a schema says of properties or items beyond the named ones.
const (
	extraImplicit extraKind = iota // Nothing: a tuple takes any rest, and an object is free-form.
	extraClosed                    // None.
	extraOpen                      // A schema for them.
)

type extra struct {
	kind      extraKind
	value     *typ // extraOpen
	recursive bool // extraOpen: value mentions a recursive type
}

type field struct {
	value    typ
	required bool
}

// objectType is the type of an object schema. One that names fields without declaring a schema for
// others is closed, since the generated types take the named fields to be all there are: a
// misspelled argument fails excess-property checks rather than reaching a server that ignores it,
// and a result keeps its fields under Omit, which an index signature would reduce to unknown. An
// implicit object therefore names no fields.
func objectType(fields map[string]field, extra extra) typ {
	if len(fields) > 0 && extra.kind == extraImplicit {
		extra.kind = extraClosed
	}
	return typ{kind: kindObject, fields: fields, extra: extra}
}

func parseShape(ctx context.Context, schema Object, files bool) (shape, error) {
	parser := &parser{ctx: ctx, root: schema, files: files, references: map[string]*schemaReference{}}
	value, err := parser.reference(parser.resolve("#"), 0)
	if err != nil {
		return shape{}, err
	}
	result := shape{value: value, named: map[string]typ{}}
	for _, section := range []string{"definitions", "$defs"} {
		definitions, _ := schema[section].(Object)
		for _, name := range sortedKeys(definitions) {
			pointer := "#/" + section + "/" + escapePointerToken.Replace(name)
			if result.named[name], err = parser.reference(parser.resolve(pointer), 0); err != nil {
				return shape{}, err
			}
		}
	}
	var recursive []string
	for name, ref := range parser.references {
		if ref.declaration != nil {
			recursive = append(recursive, name)
		}
	}
	slices.Sort(recursive)
	for _, name := range recursive {
		result.declared = append(result.declared, parser.references[name].declaration)
	}
	return result, nil
}

var escapePointerToken = strings.NewReplacer("~", "~0", "/", "~1")

const schemaDepthLimit = 128

// The parser owns a graph for one schema. Edges use the original reference string, so equivalent
// JSON Pointer spellings keep their own declarations and cycle membership.
type parser struct {
	ctx        context.Context
	root       Value
	files      bool
	references map[string]*schemaReference
	nextIndex  int
	open       []*schemaReference // References awaiting a strongly connected component.
	deepest    int                // Deepest parse in the current expansion.
	mentions   int                // Times a recursive type has been named.
}

type schemaReference struct {
	name   string
	target Value
	err    error

	index       int // Zero until the cycle search visits this node.
	onStack     bool
	selfDefined bool

	parsing     bool
	declaration *declaration
	cached      bool
	height      int // Additional parse depth needed by the cached value.
	value       typ
}

// resolve looks up each pointer once. Its error is reported only if parsing actually uses it.
func (p *parser) resolve(name string) *schemaReference {
	if ref := p.references[name]; ref != nil {
		return ref
	}
	ref := &schemaReference{name: name}
	path, local := strings.CutPrefix(name, "#")
	if !local {
		ref.err = fmt.Errorf("external schema reference is unsupported: %s", name)
	} else if target, ok := pointer(p.root, path); ok {
		ref.target = target
	} else {
		ref.err = fmt.Errorf("unresolved schema reference: %s", name)
	}
	p.references[name] = ref
	return ref
}

// reference inlines a target unless it reaches itself through an array or object, in which case
// it is declared once and every mention of it names that declaration.
func (p *parser) reference(ref *schemaReference, depth int) (typ, error) {
	if ref.err != nil {
		return typ{}, ref.err
	}
	if ref.parsing || ref.declaration != nil {
		if ref.declaration == nil {
			ref.declaration = &declaration{cyclic: true}
		}
		p.mentions++
		return typ{kind: kindDeclared, ref: ref.declaration}, nil
	}
	if ref.index == 0 {
		p.connectReferences(ref)
	}
	if ref.selfDefined {
		return typ{kind: kindUnknown}, nil
	}
	if ref.cached && depth+ref.height <= schemaDepthLimit {
		p.deepest = max(p.deepest, depth+ref.height)
		return ref.value, p.ctx.Err()
	}
	isAlias := alias(ref.target)
	ref.parsing = !isAlias
	before, outerDepth := p.mentions, p.deepest
	p.deepest = depth
	value, err := p.parse(ref.target, depth)
	peak := p.deepest
	p.deepest = max(outerDepth, peak)
	ref.parsing = false
	if err != nil {
		return typ{}, err
	}
	if !isAlias && value.kind != kindDeclared {
		value.definition = cmp.Or(definitionName(ref.name), value.definition)
	}
	if ref.declaration != nil {
		ref.declaration.definition, value.definition = value.definition, ""
		ref.declaration.value = value
		return typ{kind: kindDeclared, ref: ref.declaration}, nil
	}
	// An expansion that reached neither a declaration nor the depth cutoff is independent of the
	// caller's active references. Its containers can be shared until the compiler rewrites them.
	if p.mentions == before && peak <= schemaDepthLimit {
		ref.value, ref.height, ref.cached = value, peak-depth, true
	}
	return value, nil
}

// definitionName is the name a reference gives its target: its key in the root's definitions or
// $defs section, if it is one.
func definitionName(reference string) string {
	for _, section := range []string{"#/definitions/", "#/$defs/"} {
		if name, ok := strings.CutPrefix(reference, section); ok && !strings.Contains(name, "/") {
			return unescape(name)
		}
	}
	return ""
}

// connectReferences uses Tarjan's algorithm to identify cycles of references and combinators.
// A cycle without an array or object, as in `type T = T | string`, cannot be declared.
func (p *parser) connectReferences(ref *schemaReference) int {
	p.nextIndex++
	ref.index = p.nextIndex
	ref.onStack = true
	p.open = append(p.open, ref)

	low := ref.index
	self := false
	transparentReferences(ref.target, func(name string) {
		next := p.resolve(name)
		switch {
		case next.err != nil:
			// The ordered parse reports errors, including whether it reaches this reference.
		case next == ref:
			self = true
		case next.index == 0:
			low = min(low, p.connectReferences(next))
		case next.onStack:
			low = min(low, next.index)
		}
	})
	if low == ref.index {
		cyclic := self || p.open[len(p.open)-1] != ref
		for {
			last := len(p.open) - 1
			member := p.open[last]
			p.open = p.open[:last]
			member.onStack = false
			member.selfDefined = cyclic
			if member == ref {
				break
			}
		}
	}
	return low
}

// transparentReferences follows the first applicable combinator and stops at structural schemas.
func transparentReferences(schema Value, visit func(string)) {
	object, _ := schema.(Object)
	if next, ok := object["$ref"].(string); ok {
		visit(next)
		return
	}
	for _, combinator := range combinators {
		if items, ok := object[combinator.key].([]Value); ok {
			for _, item := range items {
				transparentReferences(item, visit)
			}
			return
		}
	}
}

// alias reports whether schema only names another schema: a reference, or a combinator of one.
func alias(schema Value) bool {
	object, _ := schema.(Object)
	if _, ok := object["$ref"].(string); ok {
		return true
	}
	for _, combinator := range combinators {
		if items, ok := object[combinator.key].([]Value); ok {
			return len(items) == 1 && alias(items[0])
		}
	}
	return false
}

var combinators = []struct {
	key  string
	kind typeKind
}{{"anyOf", kindUnion}, {"oneOf", kindUnion}, {"allOf", kindIntersection}}

func (p *parser) extra(value Value, present bool, depth int) (extra, error) {
	if !present {
		return extra{kind: extraImplicit}, nil
	}
	if value == false {
		return extra{kind: extraClosed}, nil
	}
	before := p.mentions
	item, err := p.parse(value, depth+1)
	if err != nil {
		return extra{}, err
	}
	return extra{kind: extraOpen, value: &item, recursive: p.mentions > before}, nil
}

func (p *parser) parseAll(items []Value, depth int) ([]typ, error) {
	types := make([]typ, len(items))
	for i, item := range items {
		value, err := p.parse(item, depth+1)
		if err != nil {
			return nil, err
		}
		types[i] = value
	}
	return types, nil
}

func (p *parser) parse(schema Value, depth int) (typ, error) {
	if err := p.ctx.Err(); err != nil {
		return typ{}, err
	}
	p.deepest = max(p.deepest, depth)
	if depth > schemaDepthLimit {
		return typ{kind: kindUnknown}, nil
	}
	object, ok := schema.(Object)
	if !ok {
		switch schema {
		case false:
			return typ{kind: kindNever}, nil
		case true:
			return typ{kind: kindUnknown}, nil
		}
		return typ{}, errors.New("schema must be an object or boolean")
	}
	if _, marked := object["x-mcp-file"]; marked && p.files {
		return typ{kind: kindFile}, nil
	}
	if reference, ok := object["$ref"].(string); ok {
		return p.reference(p.resolve(reference), depth+1)
	}
	for _, combinator := range combinators {
		if items, ok := object[combinator.key].([]Value); ok {
			types, err := p.parseAll(items, depth)
			if err != nil {
				return typ{}, err
			}
			if len(types) == 1 && types[0].kind == kindDeclared {
				return types[0], nil
			}
			return typ{kind: combinator.kind, items: types}, nil
		}
	}
	if value, ok := object["const"]; ok {
		return typ{kind: kindLiteral, literal: value}, nil
	}
	if values, ok := object["enum"].([]Value); ok {
		types := make([]typ, len(values))
		for i, value := range values {
			types[i] = typ{kind: kindLiteral, literal: value}
		}
		return typ{kind: kindUnion, items: types}, nil
	}
	if kinds, ok := object["type"].([]Value); ok {
		types := make([]typ, len(kinds))
		for i, kind := range kinds {
			variant := maps.Clone(object)
			variant["type"] = kind
			value, err := p.parse(variant, depth+1)
			if err != nil {
				return typ{}, err
			}
			types[i] = value
		}
		return typ{kind: kindUnion, items: types}, nil
	}
	kind, isString := object["type"].(string)
	switch kind {
	case "string":
		return typ{kind: kindString}, nil
	case "integer":
		return typ{kind: kindInteger}, nil
	case "number":
		return typ{kind: kindNumber}, nil
	case "boolean":
		return typ{kind: kindBoolean}, nil
	case "null":
		return typ{kind: kindNull}, nil
	case "array":
		prefix, ok := object["prefixItems"].([]Value)
		if _, declared := object["prefixItems"]; !declared {
			prefix, ok = object["items"].([]Value)
		}
		if ok {
			items, err := p.parseAll(prefix, depth)
			if err != nil {
				return typ{}, err
			}
			restKey := "additionalItems"
			if _, declared := object["prefixItems"]; declared {
				restKey = "items"
			}
			rest, declared := object[restKey]
			extra, err := p.extra(rest, declared, depth)
			if err != nil {
				return typ{}, err
			}
			count, _ := object["minItems"].(json.Number)
			min, _ := count.Int64()
			return typ{kind: kindTuple, items: items, min: int(max(min, 0)), extra: extra}, nil
		}
		items, declared := object["items"]
		if !declared {
			items = true
		}
		item, err := p.parse(items, depth+1)
		if err != nil {
			return typ{}, err
		}
		return typ{kind: kindArray, items: []typ{item}}, nil
	}
	_, hasProperties := object["properties"]
	if kind == "object" || !isString && hasProperties {
		required, _ := object["required"].([]Value)
		fields := map[string]field{}
		properties, _ := object["properties"].(Object)
		for _, key := range sortedKeys(properties) {
			value, err := p.parse(properties[key], depth+1)
			if err != nil {
				return typ{}, err
			}
			fields[key] = field{value: value, required: slices.Contains(required, Value(key))}
		}
		additional, declared := object["additionalProperties"]
		extra, err := p.extra(additional, declared, depth)
		if err != nil {
			return typ{}, err
		}
		value := objectType(fields, extra)
		// A title names an object only if it names fields: tools title every property, and the type
		// of a free-form one is not worth a name.
		if title, ok := object["title"].(string); ok && len(fields) > 0 {
			value.definition = title
		}
		return value, nil
	}
	return typ{kind: kindUnknown}, nil
}
